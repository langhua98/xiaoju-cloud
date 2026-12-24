package relay

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/thumb"
)

// 照片大图也走中转：GET /rp/{id}?exp&sig 是最长边 1600 的 JPEG（和家里电脑的 /pv/ 一样，见 thumb.Preview）。
// 中转从 Telegram 取原图、在机房里缩小，家里电脑只给索引，不用把几百 KB 的大图从家里的上传带宽送出去。
// 做好的放在内存里（不写磁盘：解密后的照片不该留在中转的磁盘上），超过 previewCacheBytes 丢掉最久没看的。

const (
	previewCacheBytes = 128 << 20
	previewWorkers    = 2 // 同时生成几张（占 CPU 和内存）
)

type previewCache struct {
	slots   chan struct{}
	mu      sync.Mutex
	items   map[uuid.UUID]*list.Element
	order   *list.List
	bytes   int
	pending map[uuid.UUID]*previewCall
}

type previewEntry struct {
	id   uuid.UUID
	jpeg []byte
}

type previewCall struct {
	done chan struct{}
	jpeg []byte
	err  error
}

func newPreviewCache() *previewCache {
	return &previewCache{
		slots: make(chan struct{}, previewWorkers), items: map[uuid.UUID]*list.Element{},
		order: list.New(), pending: map[uuid.UUID]*previewCall{},
	}
}

func (c *previewCache) get(id uuid.UUID) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[id]; ok {
		c.order.MoveToFront(e)
		return e.Value.(*previewEntry).jpeg
	}
	return nil
}

func (c *previewCache) put(id uuid.UUID, jpeg []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[id]; ok || len(jpeg) > previewCacheBytes/4 {
		return
	}
	c.items[id] = c.order.PushFront(&previewEntry{id: id, jpeg: jpeg})
	c.bytes += len(jpeg)
	for c.bytes > previewCacheBytes {
		old := c.order.Remove(c.order.Back()).(*previewEntry)
		delete(c.items, old.id)
		c.bytes -= len(old.jpeg)
	}
}

// GET /rp/{id}?exp=..&sig=..：大图预览。链接还是家里电脑签的那个（和 /rl/ 同一个签名），中转原样转给电脑核对。
func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	if s.opt.Thumbs == nil {
		http.Error(w, "previews are not available on this relay", http.StatusNotFound)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp || q.Get("sig") == "" {
		http.Error(w, "invalid or expired link", http.StatusForbidden)
		return
	}
	// 每次都向电脑核对链接（有缓存，10 分钟内不重复问），做好的大图缓存不能绕过签名
	m, dek, status, err := s.lookup(r.Context(), id, q.Get("exp"), q.Get("sig"))
	if err != nil {
		if s.opt.Log != nil && status >= 500 {
			s.opt.Log.Warn("relay: index lookup failed", "file", id, "err", err)
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !s.opt.Thumbs.SupportsPreview(m.Mime) {
		http.Error(w, "no preview for this file", http.StatusNotFound)
		return
	}
	jpeg, err := s.makePreview(r.Context(), id, m, dek)
	switch {
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, thumb.ErrNoThumbnail):
		http.Error(w, "no preview for this file", http.StatusNotFound)
		return
	case err != nil:
		if s.opt.Log != nil {
			s.opt.Log.Warn("relay: preview failed", "file", id, "err", err)
		}
		http.Error(w, "preview failed", http.StatusBadGateway)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Content-Length", strconv.Itoa(len(jpeg)))
	h.Set("Cache-Control", "private, max-age=3600")
	w.Write(jpeg)
}

// makePreview：缓存里有就用；同一张同时只做一次，做的过程不随请求取消（划走了，做好的下次直接用）。
func (s *Server) makePreview(ctx context.Context, id uuid.UUID, m *Meta, dek []byte) ([]byte, error) {
	c := s.previews
	if b := c.get(id); b != nil {
		return b, nil
	}
	c.mu.Lock()
	call, ok := c.pending[id]
	if !ok {
		call = &previewCall{done: make(chan struct{})}
		c.pending[id] = call
		go func() {
			c.slots <- struct{}{}
			bg := context.Background()
			call.jpeg, call.err = s.opt.Thumbs.Preview(bg, func(ctx context.Context) (io.ReadSeekCloser, error) {
				return service.NewFileReaderWithBackup(ctx, s.opt.Driver, s.opt.Backup, dek, m.Parts, s.opt.Log), nil
			})
			<-c.slots
			if call.err == nil {
				c.put(id, call.jpeg)
			}
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			close(call.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return call.jpeg, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
