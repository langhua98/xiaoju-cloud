package api

import (
	"context"
	"crypto/hmac"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/relay"
)

// 视频中转（见 internal/relay）的家里电脑这一头：
//   - 拿视频链接时另给一个 stream：走中转的地址（中转在机房，直接从 Telegram 取视频，不经过家里电脑的上传带宽）；
//   - GET /relay/files/{id}?exp&sig：中转来要索引（分块位置、包裹过的文件密钥），要带 X-Relay-Key。
//
// 每 5 分钟看一次中转在不在（顺便让 Hugging Face 的 Space 别睡着）；不在时不给 stream，客户端照旧直接播。

type relayState struct {
	url      string
	key      string
	ok       atomic.Bool
	previews atomic.Bool // 中转能做照片大图（/rp/，新版中转的 /healthz 回 "ok previews"）
	uploads  atomic.Bool // 中转能收手机加密好的分块（/ru/，见 sealed.go）
}

func newRelayState(url, token string) *relayState {
	url = strings.TrimRight(strings.TrimSpace(url), "/")
	if url == "" {
		return nil
	}
	return &relayState{url: url, key: relay.Key(token)}
}

// RunRelayCheck 定期检查中转是否在线。没配置中转时立即返回。
func (s *Server) RunRelayCheck(ctx context.Context, every time.Duration) {
	r := s.videoRelay
	if r == nil {
		return
	}
	client := &http.Client{Timeout: 90 * time.Second} // Space 睡着了要唤醒，第一次会久一点
	check := func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+"/healthz", nil)
		if err != nil {
			return
		}
		ok, previews, uploads := false, false, false
		if resp, err := client.Do(req); err == nil {
			ok = resp.StatusCode == http.StatusOK
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			previews = ok && strings.Contains(string(body), "previews")
			uploads = ok && strings.Contains(string(body), "uploads")
			resp.Body.Close()
		}
		r.previews.Store(previews)
		r.uploads.Store(uploads)
		if ok != r.ok.Swap(ok) && s.log != nil {
			s.log.Info("video relay", "url", r.url, "online", ok)
		}
	}
	check()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}

// streamLink：视频、照片走中转的原文件地址；没配置中转、中转不在线或者不是视频、照片时返回空。
func (s *Server) streamLink(f *meta.File, query string) string {
	r := s.videoRelay
	if r == nil || !r.ok.Load() || !strings.HasPrefix(f.Mime, "video/") && !strings.HasPrefix(f.Mime, "image/") {
		return ""
	}
	return r.url + "/rl/" + f.ID.String() + "?" + query
}

// previewLink：照片、视频的大图预览地址。中转在线并且能做大图时走中转（机房从 Telegram 取原图缩小，
// 不经过家里电脑的上传带宽），否则走家里电脑的 /pv/。
func (s *Server) previewLink(f *meta.File, query string) string {
	if r := s.videoRelay; r != nil && r.ok.Load() && r.previews.Load() {
		return r.url + "/rp/" + f.ID.String() + "?" + query
	}
	return "/pv/" + f.ID.String() + "?" + query
}

// relayStream 签一个 6 小时的下载签名（和网页的下载链接一样），返回走中转的播放地址；用不了中转时返回空。
func (s *Server) relayStream(f *meta.File) string {
	exp := time.Now().Add(downloadLinkTTL).Unix()
	return s.streamLink(f, fmt.Sprintf("exp=%d&sig=%s", exp, s.linkSig(f.ID, exp)))
}

// GET /relay/files/{id}?exp=..&sig=..：给中转的索引。链接签名和下载链接一样（中转原样转过来），另外要 X-Relay-Key。
func (s *Server) relayIndex(w http.ResponseWriter, r *http.Request) {
	rs := s.videoRelay
	if rs == nil || !hmac.Equal([]byte(r.Header.Get(relay.KeyHeader)), []byte(rs.key)) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp || !hmac.Equal([]byte(q.Get("sig")), []byte(s.linkSig(id, exp))) {
		writeError(w, http.StatusForbidden, "invalid or expired link")
		return
	}
	ctx := r.Context()
	f, err := s.svc.Store().Get(ctx, s.userID, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if f.Type != meta.TypeFile || f.TrashedAt != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	parts, err := s.svc.Store().ListParts(ctx, f.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, relay.Meta{
		Name: f.Name, Mime: f.Mime, Size: f.Size, UpdatedAt: f.UpdatedAt, DEKWrapped: f.DEKWrapped, Parts: parts,
	})
}
