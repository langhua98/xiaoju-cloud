package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/relay"
	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// 集成测试：手机自己加密、经中转写进存储，家里电脑只收密钥和收据；下载回来是原文。传过的跳过；收据改了不认。
func TestSealedUpload(t *testing.T) {
	dbURL := os.Getenv("XIAOJU_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("XIAOJU_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := db.MigrateUp(ctx, pool, migrations.FS); err != nil {
		t.Fatal(err)
	}
	store := meta.NewStore(pool)
	userID, _ := store.EnsureUser(ctx, "it-sealed-"+uuid.NewString()[:8])
	driver, _ := local.New(t.TempDir())
	master, _ := crypto.NewKey()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := service.New(store, driver, service.Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log})

	// 中转和家里电脑用同一个存储（代替 Telegram）、同一个管理员令牌
	rs := httptest.NewServer(relay.New(relay.Options{AdminToken: "tok", MasterKey: master, Driver: driver, TempDir: t.TempDir(), Log: log}).Handler())
	defer rs.Close()
	home := New(svc, Options{UserID: userID, Token: "tok", Log: log, RelayURL: rs.URL})
	ts := httptest.NewServer(home.Handler())
	defer ts.Close()

	call := func(method, url, body string, hdr ...string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("X-Xiaoju-Token", "tok")
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	plain := make([]byte, 2500)
	rand.Read(plain)
	sum := sha256.Sum256(plain)
	dek, _ := crypto.NewKey()
	start := fmt.Sprintf(`{"size":%d,"sha256":"%s","key":"%s"}`, len(plain), hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(dek))

	// 中转还没报到（不在线）：叫手机走老路
	if code, out := call("POST", ts.URL+"/api/sealed/start", start, "X-File-Name", "IMG_1.HEIC"); code != 503 || out["code"] != "relay_unavailable" {
		t.Fatalf("relay offline: %d %v", code, out)
	}
	home.videoRelay.ok.Store(true)
	home.videoRelay.uploads.Store(true)

	code, out := call("POST", ts.URL+"/api/sealed/start", start, "X-File-Name", "IMG_1.HEIC", "X-Taken-At", "1700000000")
	if code != 200 || out["result"] != "upload" {
		t.Fatalf("start: %d %v", code, out)
	}
	id := out["id"].(string)
	partSize := int(out["part_size"].(float64))
	base, query := out["relay"].(string), out["query"].(string)

	type part struct {
		IV      string        `json:"iv"`
		Receipt relay.Receipt `json:"receipt"`
	}
	var parts []part
	for no := 0; no*partSize < len(plain); no++ {
		chunk := plain[no*partSize : min(len(plain), (no+1)*partSize)]
		iv, _ := crypto.NewIV()
		st, _ := crypto.NewCTRAt(dek, iv, 0)
		enc := make([]byte, len(chunk))
		st.XORKeyStream(enc, chunk)
		req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/%d?%s", base, no, query), bytes.NewReader(enc))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var rc relay.Receipt
		json.NewDecoder(resp.Body).Decode(&rc)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("part %d: %d", no, resp.StatusCode)
		}
		parts = append(parts, part{IV: base64.StdEncoding.EncodeToString(iv), Receipt: rc})
	}

	// 改过的收据不认
	forged := append([]part(nil), parts...)
	forged[1].Receipt.MessageID++
	b, _ := json.Marshal(map[string]any{"parts": forged})
	if code, out := call("POST", ts.URL+"/api/sealed/"+id+"/finish", string(b)); code != 400 || out["code"] != "bad_receipt" {
		t.Fatalf("forged receipt: %d %v", code, out)
	}
	// 少一块不认
	b, _ = json.Marshal(map[string]any{"parts": parts[:2]})
	if code, out := call("POST", ts.URL+"/api/sealed/"+id+"/finish", string(b)); code != 400 || out["code"] != "bad_parts" {
		t.Fatalf("missing part: %d %v", code, out)
	}
	b, _ = json.Marshal(map[string]any{"parts": parts})
	code, out = call("POST", ts.URL+"/api/sealed/"+id+"/finish", string(b))
	if code != 201 || out["name"] != "IMG_1.HEIC" {
		t.Fatalf("finish: %d %v", code, out)
	}

	// 下载回来是原文
	req, _ := http.NewRequest("GET", ts.URL+"/api/files/"+id+"/content", nil)
	req.Header.Set("X-Xiaoju-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, plain) {
		t.Fatalf("download: %d bytes, status %d", len(got), resp.StatusCode)
	}
	f, _ := store.Get(ctx, userID, uuid.MustParse(id))
	if f.Size != int64(len(plain)) || !bytes.Equal(f.SHA256, sum[:]) || f.TakenAt == nil {
		t.Fatalf("file record: %+v", f)
	}

	// 同一个文件再传：跳过；改了名字的同一内容：也跳过
	if code, out := call("POST", ts.URL+"/api/sealed/start", start, "X-File-Name", "IMG_1.HEIC"); code != 200 || out["result"] != "skipped" {
		t.Fatalf("again: %d %v", code, out)
	}
	if code, out := call("POST", ts.URL+"/api/sealed/start", start, "X-File-Name", "IMG_1 copy.HEIC"); code != 200 || out["same_content"] != true {
		t.Fatalf("renamed: %d %v", code, out)
	}
	// 老路（后台扩展）传同一张：也认出传过
	req, _ = http.NewRequest("POST", ts.URL+"/api/ingest", bytes.NewReader(plain))
	req.Header.Set("X-File-Name", "IMG_1.HEIC")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var ing map[string]any
	json.NewDecoder(resp.Body).Decode(&ing)
	resp.Body.Close()
	if ing["result"] != "skipped" {
		t.Fatalf("ingest after sealed upload: %v", ing)
	}
}
