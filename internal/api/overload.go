package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 请求太多时别把电脑挤爆，出了问题能看出是哪个接口。
//
// 以前有几次几分钟里涌进来上万个请求（12-13、12-16、12-21、12-24 都有），数据库只有几条连接，大家排队等，
// 客户端等不及就走了，日志里留下几万行 "request failed: context canceled"，却看不出是哪个接口。
// 那时候看视频要先向电脑拿播放地址、中转也要向电脑要索引，全都排在后面，视频就起不来。
//
//   - 短请求（查列表、缩略图、拿链接、给中转的索引……）同时最多 shortSlots 个在处理，其余的排队；
//     排了 shortWait 还没轮到就回 503 + Retry-After，客户端过一会儿再来，不再越堆越多。
//   - 上传、下载、常驻推送这类本来就长的请求不排队（它们不怎么查数据库，排队反而把下载卡住）。
//   - 出错（5xx）和客户端中途放弃的请求不再一条一条写日志，每分钟按接口汇总写一行，带上这一分钟最多同时有多少个请求。
const (
	shortSlots = 32
	shortWait  = 20 * time.Second
)

type loadGuard struct {
	slots    chan struct{}
	inflight atomic.Int64

	// 人在用的传输（看视频、下载、手机备份……，不算 agent 令牌和上传链接的请求）：正在进行几个、最后一次什么时候结束。
	// 监控录像这类后台上传先看一眼（GET /api/agent/v1/busy），人在用时先存在本机，等空闲再传。
	userXfer atomic.Int64
	userLast atomic.Int64 // Unix 秒

	mu     sync.Mutex
	peak   int64
	counts map[string]*routeCount // 这一分钟里出错或被放弃的请求，按接口
	timer  *time.Timer
}

type routeCount struct{ failed, canceled, rejected int }

func newLoadGuard() *loadGuard {
	return &loadGuard{slots: make(chan struct{}, shortSlots), counts: map[string]*routeCount{}}
}

// longRequest：本来就长的请求（传输文件内容、常驻连接、测速），不占短请求的名额。
func longRequest(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPut, r.Method == http.MethodPost && strings.HasPrefix(p, "/api/ingest"),
		strings.HasPrefix(p, "/u/"),
		strings.HasPrefix(p, "/dl/"), strings.HasPrefix(p, "/d/"), strings.HasSuffix(p, "/content"),
		strings.HasPrefix(p, "/api/restore/files/"), strings.HasPrefix(p, "/api/speedtest/"),
		strings.HasPrefix(p, "/api/agent/v1/relay"), strings.HasPrefix(p, "/api/agent/v1/stream"),
		p == "/mcp":
		return true
	}
	return false
}

// userTransfer：人发起的传文件请求（不是 agent、不是上传链接、不是常驻连接）。
func userTransfer(r *http.Request) bool {
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/agent/") || strings.HasPrefix(p, "/u/") || p == "/mcp" ||
		strings.HasPrefix(p, "/api/speedtest/") || rawConn(r) {
		return false
	}
	return longRequest(r) || strings.HasPrefix(p, "/relay/files/") // 中转来要索引 = 有人正在通过中转看视频、下载
}

// GET /api/agent/v1/busy：人是不是正在用云盘传东西。后台上传（监控录像）在 busy 时先等一等。
//
//	{"busy": true, "user_transfers": 2, "idle_seconds": 0}
//
// busy = 正有人在传，或者最后一次结束还不到 busyGrace（看视频时请求是一段一段的，中间有空档）。
func (s *Server) agentBusy(w http.ResponseWriter, r *http.Request) {
	g := s.load
	n := g.userXfer.Load()
	idle := int64(-1)
	if last := g.userLast.Load(); last > 0 {
		idle = time.Now().Unix() - last
	}
	busy := n > 0 || (idle >= 0 && idle < int64(busyGrace/time.Second))
	writeJSON(w, http.StatusOK, map[string]any{"busy": busy, "user_transfers": n, "idle_seconds": idle})
}

const busyGrace = 60 * time.Second

// rawConn：要接管连接的请求（websocket），不包装 ResponseWriter，只计数。
func rawConn(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func (s *Server) guard(next http.Handler) http.Handler {
	g := s.load
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := g.inflight.Add(1)
		defer g.inflight.Add(-1)
		g.notePeak(n)
		if userTransfer(r) {
			g.userXfer.Add(1)
			g.userLast.Store(time.Now().Unix())
			defer func() {
				g.userXfer.Add(-1)
				g.userLast.Store(time.Now().Unix())
			}()
		}

		if !longRequest(r) && !rawConn(r) {
			t := time.NewTimer(shortWait)
			select {
			case g.slots <- struct{}{}:
				t.Stop()
				defer func() { <-g.slots }()
			case <-t.C:
				g.record(r, routeKey(r), func(c *routeCount) { c.rejected++ }, s)
				w.Header().Set("Retry-After", "5")
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "server busy, try again shortly", "code": "busy"})
				return
			case <-r.Context().Done():
				t.Stop()
				g.record(r, routeKey(r), func(c *routeCount) { c.canceled++ }, s)
				return
			}
		}
		if rawConn(r) {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		switch {
		case r.Context().Err() != nil:
			g.record(r, routeKey(r), func(c *routeCount) { c.canceled++ }, s)
		case sw.status >= 500 && sw.status != http.StatusServiceUnavailable:
			g.record(r, routeKey(r), func(c *routeCount) { c.failed++ }, s)
		}
	})
}

func (g *loadGuard) notePeak(n int64) {
	g.mu.Lock()
	if n > g.peak {
		g.peak = n
	}
	g.mu.Unlock()
}

func (g *loadGuard) record(r *http.Request, key string, bump func(*routeCount), s *Server) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.counts[key]
	if c == nil {
		c = &routeCount{}
		g.counts[key] = c
	}
	bump(c)
	if g.timer == nil {
		g.timer = time.AfterFunc(time.Minute, func() { g.flush(s) })
	}
}

// flush 把这一分钟的汇总写一行日志。
func (g *loadGuard) flush(s *Server) {
	g.mu.Lock()
	counts, peak := g.counts, g.peak
	g.counts, g.peak, g.timer = map[string]*routeCount{}, g.inflight.Load(), nil
	g.mu.Unlock()
	if s.log == nil || len(counts) == 0 {
		return
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	total := func(c *routeCount) int { return c.failed + c.canceled + c.rejected }
	slices.SortFunc(keys, func(a, b string) int { return total(counts[b]) - total(counts[a]) })
	var b strings.Builder
	sum := 0
	for i, k := range keys {
		c := counts[k]
		sum += total(c)
		if i < 8 {
			fmt.Fprintf(&b, "%s failed=%d canceled=%d busy=%d; ", k, c.failed, c.canceled, c.rejected)
		}
	}
	s.log.Warn("requests failed or gave up in the last minute", "total", sum, "peak_inflight", peak, "routes", strings.TrimSuffix(b.String(), "; "))
}

var idInPath = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// routeKey：路由模式（如 "GET /thumb/{id}"）；还没匹配到路由时用路径，文件 ID 换成 {id}。
func routeKey(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	p := idInPath.ReplaceAllString(r.URL.Path, "{id}")
	for _, prefix := range []string{"/u/", "/d/", "/api/s/"} { // 上传链接、分享的令牌不进日志
		if strings.HasPrefix(p, prefix) {
			p = prefix + "…"
			break
		}
	}
	return r.Method + " " + p
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap 让 http.ResponseController（上传、心跳用它 Flush、改超时）找到底下的连接。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// clientGone：客户端已经不要了（划走、取消）。这种不算服务端出错，由 guard 按接口汇总，不再每个写一行日志。
func clientGone(err error) bool {
	return errors.Is(err, context.Canceled)
}
