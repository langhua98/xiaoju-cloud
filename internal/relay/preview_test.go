package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/internal/thumb"
)

// 中转做照片大图：从（本地驱动代替的）Telegram 取加密的原图、解密、缩小成最长边 1600 的 JPEG；链接签名还是交给家里电脑核对。
func TestRelayPreview(t *testing.T) {
	gen := thumb.New(t.TempDir())
	if len(gen.Tools()) == 0 {
		t.Skip("no vips / ffmpeg")
	}
	img := image.NewRGBA(image.Rect(0, 0, 2400, 1800))
	for x := 0; x < 2400; x += 7 {
		img.Set(x, x%1800, color.RGBA{200, 80, 20, 255})
	}
	var plain bytes.Buffer
	jpeg.Encode(&plain, img, nil)

	master := bytes.Repeat([]byte{2}, 32)
	drv, _ := local.New(t.TempDir())
	dek, _ := crypto.NewKey()
	wrapped, _ := crypto.WrapKey(master, dek)
	iv, _ := crypto.NewIV()
	st, _ := crypto.NewCTRAt(dek, iv, 0)
	enc := make([]byte, plain.Len())
	st.XORKeyStream(enc, plain.Bytes())
	loc, err := drv.Put(context.Background(), storage.PutRequest{Name: "p", Body: bytes.NewReader(enc), Size: int64(len(enc))})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	parts := []meta.Part{{FileID: id, ChannelID: loc.ChannelID, MessageID: loc.MessageID, Size: int64(len(enc)), IV: iv}}

	const token = "admin"
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(KeyHeader) != Key(token) || r.URL.Query().Get("sig") != "good" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(Meta{Name: "a.jpg", Mime: "image/jpeg", Size: int64(plain.Len()),
			UpdatedAt: time.Now(), DEKWrapped: wrapped, Parts: parts})
	}))
	defer home.Close()
	rs := httptest.NewServer(New(Options{Upstream: home.URL, AdminToken: token, MasterKey: master, Driver: drv, Thumbs: gen}).Handler())
	defer rs.Close()

	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(rs.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}
	if _, b := get("/healthz"); !strings.HasPrefix(string(b), "ok previews") {
		t.Fatalf("healthz %q", b)
	}
	exp := itoa(time.Now().Add(time.Hour).Unix())
	for range 2 { // 第二次从缓存出
		resp, b := get("/rp/" + id.String() + "?exp=" + exp + "&sig=good")
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" {
			t.Fatalf("status %d type %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
		if err != nil || cfg.Width != 1600 || cfg.Height != 1200 {
			t.Fatalf("preview %dx%d, err %v", cfg.Width, cfg.Height, err)
		}
	}
	// 签名不对：缓存里有也不给
	if resp, _ := get("/rp/" + id.String() + "?exp=" + exp + "&sig=bad"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad sig: status %d", resp.StatusCode)
	}
}
