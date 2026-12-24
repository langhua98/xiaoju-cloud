package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/internal/thumb"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// 集成测试：上传后自动打标签（照片的拍摄地、设备，PDF 的类型，微信来源），全盘搜索能按标签、拍摄年月、
// 英文别名搜到，结果带标签；清掉以后 BackfillTags 能补回来（照片只读 EXIF，视频只读索引）。
func TestSearchTags(t *testing.T) {
	dbURL := os.Getenv("XIAOJU_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("XIAOJU_TEST_DATABASE_URL not set")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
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
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	gen := thumb.New(t.TempDir())
	gen.Location = shanghai
	svc := service.New(store, driver, service.Options{MasterKey: master, PartSize: 64 << 10, TempDir: t.TempDir(), Log: log, Thumbs: gen})
	ts := httptest.NewServer(New(svc, Options{UserID: userID, Token: "tok", Log: log, Location: shanghai}).Handler())
	defer ts.Close()

	call := func(method, path string, body []byte) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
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
	upload := func(name string, body []byte) uuid.UUID {
		t.Helper()
		return uuid.MustParse(call("POST", "/api/files?"+url.Values{"name": {name}}.Encode(), body)["id"].(string))
	}

	photo, err := os.ReadFile("../thumb/testdata/gps.jpg") // iPhone 15 Pro 前置镜头，2025-10-18，京都
	if err != nil {
		t.Fatal(err)
	}
	movPath := filepath.Join(t.TempDir(), "v.mov")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=32x32:d=1",
		"-metadata", "location=+39.9042+116.4074/", "-metadata", "creation_time=2024-02-10T04:00:00Z", "-c:v", "mpeg4", movPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	mov, _ := os.ReadFile(movPath)

	jpgID := upload("mmexport1700000000000.jpg", photo)
	movID := upload("IMG_0002.MOV", mov)
	pdfID := upload("发票.pdf", []byte("%PDF-1.4\n%fake\n"))
	ids := []uuid.UUID{jpgID, movID, pdfID}

	tagNames := func(id uuid.UUID) string {
		t.Helper()
		m, err := store.TagsOf(ctx, []uuid.UUID{id})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tg := range m[id] {
			out = append(out, tg.Kind+":"+tg.Name)
		}
		return strings.Join(out, ",")
	}
	want := map[uuid.UUID]string{
		jpgID: "type:照片,place:日本,place:京都府,place:京都,device:iPhone 15 Pro,device:自拍,source:微信",
		movID: "type:视频,place:中国,place:北京",
		pdfID: "type:PDF,type:文档",
	}
	waitTags := func(stage string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for _, id := range ids {
			for tagNames(id) != want[id] && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if got := tagNames(id); got != want[id] {
				t.Fatalf("%s: tags of %s = %q, want %q", stage, id, got, want[id])
			}
		}
	}
	waitTags("after upload") // 照片、视频生成缩略图时打，PDF 上传完当场打

	names := func(q string) string {
		t.Helper()
		res := call("GET", "/api/search?"+url.Values{"q": {q}}.Encode(), nil)
		var out []string
		for _, it := range res["items"].([]any) {
			out = append(out, it.(map[string]any)["name"].(string))
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	for q, w := range map[string]string{
		"京都":             "mmexport1700000000000.jpg",
		"iphone 15":      "mmexport1700000000000.jpg",
		"自拍":             "mmexport1700000000000.jpg",
		"Photo":          "mmexport1700000000000.jpg", // 英文别名 → 照片
		"wechat":         "mmexport1700000000000.jpg",
		"京都 2025年10月":    "mmexport1700000000000.jpg", // 两个词都要对上：拍摄地 + 拍摄年月（EXIF 里的）
		"京都 2024年":       "",
		"北京 2024年2月":     "IMG_0002.MOV",
		"video":          "IMG_0002.MOV",
		"pdf":            "发票.pdf",
		"文档":             "发票.pdf",
		"发票":             "发票.pdf", // 名字照样能搜
		"中国":             "IMG_0002.MOV",
		"nothing-at-all": "",
	} {
		if got := names(q); got != w {
			t.Errorf("search %q = %q, want %q", q, got, w)
		}
	}

	// 结果带标签
	res := call("GET", "/api/search?q="+url.QueryEscape("京都"), nil)
	tagsJSON, _ := json.Marshal(res["items"].([]any)[0].(map[string]any)["tags"])
	if !strings.Contains(string(tagsJSON), `{"kind":"place","name":"京都"}`) {
		t.Fatalf("result tags = %s", tagsJSON)
	}

	// 清掉标签，模拟升级前上传的文件：BackfillTags 补回来（照片只读 EXIF，视频只读索引）
	if _, err := pool.Exec(ctx, `UPDATE files SET tags_version = 0 WHERE user_id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM file_tags WHERE file_id = ANY($1)`, ids); err != nil {
		t.Fatal(err)
	}
	svc.BackfillTags(ctx)
	waitTags("after backfill")
	var left int
	pool.QueryRow(ctx, `SELECT count(*) FROM files WHERE user_id = $1 AND type = 'file' AND tags_version = 0`, userID).Scan(&left)
	if left != 0 {
		t.Fatalf("%d files left untagged after backfill", left)
	}

	// 坐标存下来了，也补回来了；地图、按标签看、时间轴都能用
	res = call("GET", "/api/map?cell=1", nil)
	if n := len(res["clusters"].([]any)); n != 2 || res["located"].(float64) != 2 || res["unlocated"].(float64) != 0 || res["places"].(float64) != 2 {
		t.Fatalf("map = %v", res)
	}
	if res = call("GET", "/api/map?cell=1&year=2025", nil); len(res["clusters"].([]any)) != 1 {
		t.Fatalf("map 2025 = %v", res)
	}
	if y, _ := json.Marshal(res["years"]); string(y) != "[2025,2024]" {
		t.Fatalf("years = %s", y)
	}
	c := res["clusters"].([]any)[0].(map[string]any)
	if c["name"] != "京都" || c["count"].(float64) != 1 || c["cover"] == "" {
		t.Fatalf("cluster = %v", c)
	}
	if out := call("GET", "/api/map?cell=1&south=39&north=41&west=115&east=118", nil)["clusters"].([]any); len(out) != 1 {
		t.Fatalf("map around Beijing = %v", out)
	}
	library := func(q url.Values) string {
		t.Helper()
		res := call("GET", "/api/library?"+q.Encode(), nil)
		var out []string
		for _, it := range res["items"].([]any) {
			out = append(out, it.(map[string]any)["name"].(string))
		}
		if int(res["total"].(float64)) != len(out) {
			t.Fatalf("library %v: total %v, got %d", q, res["total"], len(out))
		}
		return strings.Join(out, ",")
	}
	cell, _ := json.Marshal(res["cell"])
	for _, c := range []struct {
		q    url.Values
		want string
	}{
		{url.Values{"cell": {string(cell)}, "cells": {c["cells"].(string)}}, "mmexport1700000000000.jpg"},
		{url.Values{"cell": {string(cell)}, "cells": {c["cells"].(string)}, "year": {"2024"}}, ""},
		{url.Values{"tag": {"京都"}}, "mmexport1700000000000.jpg"},
		{url.Values{"tag": {"PDF"}}, "发票.pdf"},
		{url.Values{"tag": {"京"}}, ""}, // 一字不差才算
		{url.Values{}, "mmexport1700000000000.jpg,IMG_0002.MOV"},
		{url.Values{"nogeo": {"1"}}, ""},
	} {
		if got := library(c.q); got != c.want {
			t.Errorf("library %v = %q, want %q", c.q, got, c.want)
		}
	}
	counts := map[string]float64{}
	for _, it := range call("GET", "/api/tags", nil)["items"].([]any) {
		m := it.(map[string]any)
		counts[m["name"].(string)] = m["count"].(float64)
	}
	if counts["京都"] != 1 || counts["北京"] != 1 || counts["PDF"] != 1 || counts["自拍"] != 1 || counts["日本"] != 0 {
		t.Fatalf("tag counts = %v", counts)
	}

	// 放进「旅行」文件夹：时间轴、信息卡；改成私密后哪里都不再出现
	folder := call("POST", "/api/folders", []byte(`{"name":"旅行"}`))["id"].(string)
	if _, err := pool.Exec(ctx, `UPDATE files SET parent_id = $1 WHERE id = ANY($2)`, folder, ids); err != nil {
		t.Fatal(err)
	}
	res = call("GET", "/api/folders/"+folder+"/timeline", nil)
	var got []string
	for _, m := range res["months"].([]any) {
		m := m.(map[string]any)
		got = append(got, fmt.Sprint(m["year"], "-", m["month"], "@", m["offset"], "x", m["count"]))
	}
	kids := call("GET", "/api/folders/"+folder+"/children?sort=name", nil)["items"].([]any)
	if kids[0].(map[string]any)["name"] != "IMG_0002.MOV" {
		t.Fatalf("sorted by name = %v", kids)
	}
	if p := call("GET", "/api/folders/"+folder+"/children?limit=10&offset=1", nil)["items"].([]any)[0].(map[string]any)["place"]; p != "京都" {
		t.Fatalf("place = %v", p)
	}
	for f, want := range map[string]int{folder: 1, uuid.NewString(): 0} {
		if got := call("GET", "/api/search?folder="+f+"&q="+url.QueryEscape("京都"), nil)["items"].([]any); len(got) != want {
			t.Fatalf("search in %s = %v", f, got)
		}
	}
	// PDF 是刚上传的，按时间排在最前面，所以照片从第 1 个开始
	if want := "2025-10@1x1 2024-2@2x1"; strings.Join(got, " ") != want || res["photos"].(float64) != 1 || res["videos"].(float64) != 1 {
		t.Fatalf("timeline = %v, want %s", got, want)
	}
	if info := call("GET", "/api/files/"+jpgID.String()+"/info", nil); info["folder"] != "旅行" || len(info["tags"].([]any)) != 7 {
		t.Fatalf("info = %v", info)
	}
	if _, err := pool.Exec(ctx, `UPDATE files SET private = true WHERE id = $1`, folder); err != nil {
		t.Fatal(err)
	}
	if n := len(call("GET", "/api/map?cell=1", nil)["clusters"].([]any)); n != 0 || library(url.Values{}) != "" || len(call("GET", "/api/tags", nil)["items"].([]any)) != 0 {
		t.Fatal("private files leaked into the map, library or tags")
	}
}

// 聚合：挨得近的归成一叠（压在格子线两边的也是），离得远的分开；每张照片正好在一叠里。
func TestClusterPoints(t *testing.T) {
	pts := []meta.GeoPoint{
		{ID: uuid.New(), Lat: 35.01, Lon: 135.999, Place: "京都"},
		{ID: uuid.New(), Lat: 35.01, Lon: 136.001, Place: "京都"},
		{ID: uuid.New(), Lat: 34.99, Lon: 136.001, Place: "大津"},
		{ID: uuid.New(), Lat: 39.90, Lon: 116.40, Place: "北京"},
	}
	out := clusterPoints(pts, 1)
	if len(out) != 2 || out[0].Count != 3 || out[0].Name != "京都" || out[0].Places != 2 || out[0].cover != pts[0].ID || out[1].Name != "北京" {
		t.Fatalf("clusters = %+v", out)
	}
	if out := clusterPoints(pts, 1.0/1024); len(out) != 4 {
		t.Fatalf("zoomed in: %d clusters, want 4", len(out))
	}
}
