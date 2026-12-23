package rekey

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/gdrive"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

func TestRekey(t *testing.T) {
	url := os.Getenv("XIAOJU_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("XIAOJU_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := isolatedDB(t, ctx, url)
	if _, err := db.MigrateUp(ctx, pool, migrations.FS); err != nil {
		t.Fatal(err)
	}
	store := meta.NewStore(pool)
	userID, _ := store.EnsureUser(ctx, "rekey-test")
	dir := t.TempDir()
	drv, _ := local.New(dir)
	oldKey, _ := crypto.NewKey()
	newKey, _ := crypto.NewKey()
	opts := func(k []byte) service.Options {
		return service.Options{MasterKey: k, PartSize: 1000, TempDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}
	}
	svc := service.New(store, drv, opts(oldKey))

	// 一个普通文件、一个永久删除了（还能找回）的文件
	data, gone := randBytes(2500), randBytes(1500)
	f, err := svc.Upload(ctx, service.UploadRequest{UserID: userID, Name: "a.jpg", Body: bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.Upload(ctx, service.UploadRequest{UserID: userID, Name: "b.jpg", Body: bytes.NewReader(gone)})
	if err != nil {
		t.Fatal(err)
	}
	store.Trash(ctx, userID, p.ID)
	if err := svc.Purge(ctx, userID, p.ID); err != nil {
		t.Fatal(err)
	}
	// 缩略图（一张正常的、一张谁也解不开的）、谷歌授权令牌、格子口令
	thumb, _ := crypto.Seal(oldKey, []byte("jpeg"), service.ThumbAAD(f.ID))
	junkKey, _ := crypto.NewKey()
	g, err := svc.Upload(ctx, service.UploadRequest{UserID: userID, Name: "c.jpg", Body: bytes.NewReader([]byte("c"))})
	if err != nil {
		t.Fatal(err)
	}
	junk, _ := crypto.Seal(junkKey, []byte("jpeg"), service.ThumbAAD(g.ID))
	refresh, _ := crypto.Seal(oldKey, []byte("token"), []byte(gdrive.RefreshAAD))
	grid, _ := crypto.WrapKey(oldKey, []byte(`{"rule":1}`))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO thumbnails (file_id, data) VALUES ($1, $2), ($3, $4)`, []any{f.ID, thumb, g.ID, junk}},
		{`INSERT INTO gdrive_accounts (user_id, refresh_sealed) VALUES ($1, $2)`, []any{userID, refresh}},
		{`INSERT INTO grid_rule (id, rule_wrapped) VALUES (1, $1)`, []any{grid}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	// 旧主密钥填错：一处也不改
	if _, err := Run(ctx, pool, junkKey, newKey); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("wrong old key: %v", err)
	}
	if _, rd, err := svc.Open(ctx, userID, f.ID); err != nil {
		t.Fatalf("a failed run changed something: %v", err)
	} else {
		rd.Close()
	}

	res, err := Run(ctx, pool, oldKey, newKey)
	if err != nil {
		t.Fatal(err)
	}
	want := Result{Files: 2, Purged: 1, Thumbnails: 1, DroppedThumbs: 1, GDrive: 1, Grid: 1}
	if res != want {
		t.Fatalf("rekey: %+v, want %+v", res, want)
	}
	// 再跑一次：都已经是新主密钥了
	if res, err := Run(ctx, pool, oldKey, newKey); err != nil || res.Changed() != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}

	// 换成新主密钥以后：文件、找回的文件、缩略图、令牌、格子口令都还能用；旧主密钥什么也解不开
	svc2 := service.New(store, drv, opts(newKey))
	read := func(id [16]byte, want []byte) {
		t.Helper()
		_, rd, err := svc2.Open(ctx, userID, id)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rd)
		rd.Close()
		if !bytes.Equal(got, want) {
			t.Fatal("content differs after the master key change")
		}
	}
	read(f.ID, data)
	if _, err := svc2.RestorePurged(ctx, userID, p.ID); err != nil {
		t.Fatal(err)
	}
	read(p.ID, gone)
	if got, err := svc2.Thumbnail(ctx, userID, f.ID); err != nil || string(got) != "jpeg" {
		t.Fatalf("thumbnail: %q %v", got, err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM thumbnails WHERE file_id = $1`, g.ID).Scan(&n)
	if n != 0 {
		t.Fatal("unreadable thumbnail kept")
	}
	var sealed, wrapped, dek []byte
	pool.QueryRow(ctx, `SELECT refresh_sealed FROM gdrive_accounts`).Scan(&sealed)
	if tok, err := crypto.Open(newKey, sealed, []byte(gdrive.RefreshAAD)); err != nil || string(tok) != "token" {
		t.Fatalf("google token: %q %v", tok, err)
	}
	pool.QueryRow(ctx, `SELECT rule_wrapped FROM grid_rule`).Scan(&wrapped)
	if rule, err := crypto.UnwrapKey(newKey, wrapped); err != nil || string(rule) != `{"rule":1}` {
		t.Fatalf("grid rule: %q %v", rule, err)
	}
	pool.QueryRow(ctx, `SELECT dek_wrapped FROM files WHERE id = $1`, f.ID).Scan(&dek)
	if _, err := crypto.UnwrapKey(oldKey, dek); err == nil {
		t.Fatal("old master key still opens a file key")
	}
}

func isolatedDB(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	admin, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "test_" + hex.EncodeToString(randBytes(6))
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	pool, err := db.Connect(ctx, url+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
