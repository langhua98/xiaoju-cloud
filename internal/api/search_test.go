package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// 集成测试：全盘搜索按名字（不分大小写）找子文件夹里的文件和文件夹，带路径；私密文件夹里的要 private=1 才搜得到；
// 回收站里的不出现；%、_ 当普通字符。
func TestSearch(t *testing.T) {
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
	driver, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := meta.NewStore(pool)
	userID, err := store.EnsureUser(ctx, "it-"+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, `DELETE FROM files WHERE user_id = $1`, userID) // 上次跑剩下的
	master, _ := crypto.NewKey()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := service.New(store, driver, service.Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log})
	ts := httptest.NewServer(New(svc, Options{UserID: userID, Token: "tok", Log: log}).Handler())
	defer ts.Close()

	call := func(method, path string, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		if body != "" && strings.HasPrefix(body, "{") {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
		}
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	folder := func(name, parent string) string {
		body := `{"name":"` + name + `"`
		if parent != "" {
			body += `,"parent_id":"` + parent + `"`
		}
		return call("POST", "/api/folders", body+"}")["id"].(string)
	}
	upload := func(name, parent string) string {
		q := url.Values{"name": {name}}
		if parent != "" {
			q.Set("parent_id", parent)
		}
		return call("POST", "/api/files?"+q.Encode(), "hello "+name)["id"].(string)
	}

	trip := folder("旅行", "")
	kyoto := folder("Kyoto 2025", trip)
	upload("kyoto-temple.jpg", kyoto)
	upload("notes.txt", "")
	upload("100%_done.txt", "")
	gone := upload("kyoto-old.jpg", trip)
	call("DELETE", "/api/files/"+gone, "")
	secret := folder("私密", "")
	upload("kyoto-secret.jpg", secret)
	call("PATCH", "/api/files/"+secret, `{"private":true}`)

	paths := func(q string) []string {
		t.Helper()
		res := call("GET", "/api/search?"+q, "")
		var out []string
		for _, it := range res["items"].([]any) {
			out = append(out, it.(map[string]any)["path"].(string))
		}
		return out
	}
	if got := strings.Join(paths("q=KYOTO"), ","); got != "/旅行/Kyoto 2025,/旅行/Kyoto 2025/kyoto-temple.jpg" {
		t.Fatalf("search KYOTO = %s", got)
	}
	if got := strings.Join(paths("q=kyoto&private=1"), ","); !strings.Contains(got, "/私密/kyoto-secret.jpg") {
		t.Fatalf("private=1 should include private folders: %s", got)
	}
	if got := strings.Join(paths("q="+url.QueryEscape("%_")), ","); got != "/100%_done.txt" {
		t.Fatalf("search %%_ = %s", got)
	}
	if got := paths("q=nothing-like-this"); len(got) != 0 {
		t.Fatalf("expected no results, got %v", got)
	}

	req, _ := http.NewRequest("GET", ts.URL+"/api/search?q=", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty q: status %d", resp.StatusCode)
	}
	resp, err = http.Get(ts.URL + "/api/search?q=kyoto")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no auth: status %d", resp.StatusCode)
	}
}
