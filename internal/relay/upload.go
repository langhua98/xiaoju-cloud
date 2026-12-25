package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/storage"
)

// 手机自己加密的上传经中转写进 Telegram（家里电脑那一头见 internal/api/sealed.go、internal/service/sealed.go）：
//
//	手机 ──POST /api/sealed/start──▶ 家里电脑：给通行证（只能传这一个文件、这么大、几小时内有效）
//	手机 ──PUT /ru/{id}/{part}（密文）──▶ 中转 ──▶ Telegram 主频道；中转回一张签了名的收据
//	手机 ──POST /api/sealed/{id}/finish（收据）──▶ 家里电脑：核对收据、记下分块
//
// 中转只见到密文（文件密钥只在手机和家里电脑上），不知道文件名，也不连数据库。备份频道由家里电脑的后台同步复制。

// UploadTicket 是家里电脑签给手机、手机带给中转的通行证：文件 ID、整个文件多大、按多大切块、什么时候过期。
type UploadTicket struct {
	File     uuid.UUID
	Size     int64
	PartSize int64
	Expires  int64 // unix 秒
}

// Query 是带在中转地址上的参数（含签名）。
func (t UploadTicket) Query(adminToken string) string {
	return fmt.Sprintf("size=%d&part_size=%d&exp=%d&sig=%s", t.Size, t.PartSize, t.Expires, t.sig(adminToken))
}

func (t UploadTicket) sig(adminToken string) string {
	m := hmac.New(sha256.New, []byte("xiaoju sealed upload ticket\x00"+Key(adminToken)))
	fmt.Fprintf(m, "%s\n%d\n%d\n%d", t.File, t.Size, t.PartSize, t.Expires)
	return hex.EncodeToString(m.Sum(nil))
}

// parts 是整个文件切成几块（空文件也算一块）。
func (t UploadTicket) parts() int {
	if t.Size == 0 {
		return 1
	}
	return int((t.Size + t.PartSize - 1) / t.PartSize)
}

// partLen 是第 no 块应该多大。
func (t UploadTicket) partLen(no int) int64 {
	return min(t.PartSize, t.Size-int64(no)*t.PartSize)
}

// Receipt 是中转写好一块以后给的收据，家里电脑用 Valid 核对（手机改不了里面的数）。
type Receipt struct {
	File      uuid.UUID `json:"file"`
	Part      int       `json:"part"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"` // 密文的 SHA-256（十六进制）
	ChannelID int64     `json:"channel_id"`
	MessageID int64     `json:"message_id"`
	Sig       string    `json:"sig"`
}

func (r Receipt) sign(adminToken string) string {
	m := hmac.New(sha256.New, []byte("xiaoju sealed upload receipt\x00"+Key(adminToken)))
	fmt.Fprintf(m, "%s\n%d\n%d\n%s\n%d\n%d", r.File, r.Part, r.Size, r.SHA256, r.ChannelID, r.MessageID)
	return hex.EncodeToString(m.Sum(nil))
}

// Valid 报告收据是不是这个中转（同一个管理员令牌）签的。
func (r Receipt) Valid(adminToken string) bool {
	return hmac.Equal([]byte(r.Sig), []byte(r.sign(adminToken)))
}

// uploadSlots：同时往 Telegram 写几块。
const uploadSlots = 4

// pendingIdle：一块传到一半、这么久没有新数据就丢掉（手机下次从头传这一块）。
const pendingIdle = time.Hour

// pending 是正在收的一块：收到的密文先放进临时文件，收齐了写进 Telegram。
// 一块可以分几次传（?offset=），每次接着上次收到的地方，手机断网、Hugging Face 掐断大请求都不用从头来。
// 中转重启后临时文件没了，手机问进度（GET）得到 0，从这一块的开头重传。
type pending struct {
	mu      sync.Mutex
	file    *os.File
	got     int64
	touched time.Time
	busy    bool
}

func (s *Server) ticket(w http.ResponseWriter, r *http.Request) (UploadTicket, int, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return UploadTicket{}, 0, false
	}
	no, err := strconv.Atoi(r.PathValue("part"))
	q := r.URL.Query()
	t := UploadTicket{File: id}
	t.Size, _ = strconv.ParseInt(q.Get("size"), 10, 64)
	t.PartSize, _ = strconv.ParseInt(q.Get("part_size"), 10, 64)
	t.Expires, _ = strconv.ParseInt(q.Get("exp"), 10, 64)
	if !hmac.Equal([]byte(q.Get("sig")), []byte(t.sig(s.opt.AdminToken))) || time.Now().Unix() > t.Expires {
		http.Error(w, "invalid or expired ticket", http.StatusForbidden)
		return UploadTicket{}, 0, false
	}
	if err != nil || no < 0 || t.PartSize <= 0 || t.Size < 0 || no >= t.parts() {
		http.Error(w, "bad part", http.StatusBadRequest)
		return UploadTicket{}, 0, false
	}
	return t, no, true
}

func pendingKey(id uuid.UUID, no int) string { return id.String() + "/" + strconv.Itoa(no) }

// GET /ru/{id}/{part}?…：这一块收到多少了 {"offset": n}。
func (s *Server) uploadStatus(w http.ResponseWriter, r *http.Request) {
	t, no, ok := s.ticket(w, r)
	if !ok {
		return
	}
	var got int64
	s.upMu.Lock()
	if p := s.pending[pendingKey(t.File, no)]; p != nil {
		p.mu.Lock()
		got = p.got
		p.mu.Unlock()
	}
	s.upMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int64{"offset": got})
}

// PUT /ru/{id}/{part}?offset=n&size&part_size&exp&sig：请求体是这一块从 n 开始的密文（不带 offset 是从 0 开始）。
// 还没收齐回 202 {"offset"}；收齐了写进 Telegram，回 200 和收据。n 和已经收到的对不上回 409 {"offset"}。
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if s.opt.TempDir == "" {
		http.Error(w, "uploads are not available on this relay", http.StatusNotFound)
		return
	}
	t, no, ok := s.ticket(w, r)
	if !ok {
		return
	}
	want := t.partLen(no)
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if offset < 0 || offset > want || r.ContentLength < 0 || offset+r.ContentLength > want {
		http.Error(w, fmt.Sprintf("part %d has %d bytes", no, want), http.StatusBadRequest)
		return
	}
	key := pendingKey(t.File, no)
	s.upMu.Lock()
	s.dropIdle()
	p := s.pending[key]
	if p == nil {
		if offset != 0 {
			s.upMu.Unlock()
			conflict(w, 0)
			return
		}
		f, err := os.CreateTemp(s.opt.TempDir, "relay-up-*")
		if err != nil {
			s.upMu.Unlock()
			http.Error(w, "temp file", http.StatusInternalServerError)
			return
		}
		p = &pending{file: f, touched: time.Now()}
		s.pending[key] = p
	}
	s.upMu.Unlock()

	p.mu.Lock()
	if p.busy { // 上一个请求还挂着（手机换了网络又发了一次）：让手机等一下再问进度
		got := p.got
		p.mu.Unlock()
		conflict(w, got)
		return
	}
	if offset != p.got {
		got := p.got
		p.mu.Unlock()
		conflict(w, got)
		return
	}
	p.busy = true
	p.mu.Unlock()

	n, rerr := io.Copy(&offsetWriter{f: p.file, off: offset}, io.LimitReader(r.Body, r.ContentLength))
	p.mu.Lock()
	p.got = offset + n
	p.touched = time.Now()
	got := p.got
	p.mu.Unlock()
	// 写 Telegram 的时候也算忙：同时又来一个“收齐了”的请求不会写两份
	defer func() {
		p.mu.Lock()
		p.busy = false
		p.touched = time.Now()
		p.mu.Unlock()
	}()
	if rerr != nil || n != r.ContentLength {
		http.Error(w, fmt.Sprintf("got %d of %d bytes", n, r.ContentLength), http.StatusBadRequest)
		return
	}
	if got < want {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]int64{"offset": got})
		return
	}

	// 收齐了：写进 Telegram
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	case <-r.Context().Done():
		return
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(p.file, 0, want)); err != nil {
		http.Error(w, "read temp file", http.StatusInternalServerError)
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	start := time.Now()
	caption, _ := json.Marshal(map[string]any{"f": t.File, "p": no, "sha256": sum})
	loc, err := s.opt.Driver.Put(r.Context(), storage.PutRequest{
		Name:    fmt.Sprintf("%s.part%04d", t.File, no),
		Caption: string(caption),
		Body:    io.NewSectionReader(p.file, 0, want),
		Size:    want,
	})
	if err != nil {
		if s.opt.Log != nil && r.Context().Err() == nil {
			s.opt.Log.Warn("relay: storing an uploaded part failed", "file", t.File, "part", no, "err", err)
		}
		// 收到的留着：手机再发一次空的（offset = 这一块的大小）就会重新写
		http.Error(w, "storing the part failed; send it again", http.StatusBadGateway)
		return
	}
	s.upMu.Lock()
	delete(s.pending, key)
	s.upMu.Unlock()
	p.file.Close()
	os.Remove(p.file.Name())
	if s.opt.Log != nil {
		s.opt.Log.Info("relay: part stored", "file", t.File, "part", no, "bytes", want, "store", time.Since(start).Round(100*time.Millisecond))
	}
	rc := Receipt{File: t.File, Part: no, Size: want, SHA256: sum, ChannelID: loc.ChannelID, MessageID: loc.MessageID}
	rc.Sig = rc.sign(s.opt.AdminToken)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rc)
}

func conflict(w http.ResponseWriter, got int64) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(map[string]int64{"offset": got})
}

// dropIdle 丢掉太久没动的半块（调用时持有 upMu）。
func (s *Server) dropIdle() {
	for k, p := range s.pending {
		p.mu.Lock()
		idle := !p.busy && time.Since(p.touched) > pendingIdle
		p.mu.Unlock()
		if idle {
			p.file.Close()
			os.Remove(p.file.Name())
			delete(s.pending, k)
		}
	}
}

type offsetWriter struct {
	f   *os.File
	off int64
}

func (w *offsetWriter) Write(b []byte) (int, error) {
	n, err := w.f.WriteAt(b, w.off)
	w.off += int64(n)
	return n, err
}
