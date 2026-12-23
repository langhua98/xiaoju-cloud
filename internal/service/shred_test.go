package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// 彻底删除：已永久删除的文件连密钥一起删掉，再也找不回来；48 小时以内上传的分块顺手从两个频道删掉，
// 更早的留着（Telegram 不让 Bot 删），没了密钥也读不出来。
func TestShredPurged(t *testing.T) {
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
	userID, _ := store.EnsureUser(ctx, "shred-test")
	otherID, _ := store.EnsureUser(ctx, "shred-other")
	primaryDir, backupDir := t.TempDir(), t.TempDir()
	primary, _ := local.New(primaryDir)
	backup, _ := local.New(backupDir)
	master, _ := crypto.NewKey()
	svc := New(store, primary, Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(),
		Log: slog.New(slog.DiscardHandler), Backup: backup})

	purged := func(name string) *meta.File {
		t.Helper()
		f, err := svc.Upload(ctx, UploadRequest{UserID: userID, Name: name, Body: bytes.NewReader(randBytes(2500))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncBackupOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := store.Trash(ctx, userID, f.ID); err != nil {
			t.Fatal(err)
		}
		if err := svc.Purge(ctx, userID, f.ID); err != nil {
			t.Fatal(err)
		}
		return f
	}

	// 刚上传的：密钥没了，两个频道里的分块也删掉
	fresh := purged("fresh.jpg")
	if n := countFiles(t, primaryDir) + countFiles(t, backupDir); n != 6 {
		t.Fatalf("parts before shredding: %d, want 6", n)
	}
	if err := svc.ShredPurged(ctx, otherID, fresh.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("another user shredded it: %v", err)
	}
	if err := svc.ShredPurged(ctx, userID, fresh.ID); err != nil {
		t.Fatalf("shred: %v", err)
	}
	if n := countFiles(t, primaryDir) + countFiles(t, backupDir); n != 0 {
		t.Fatalf("recent parts left after shredding: %d", n)
	}
	if _, err := svc.RestorePurged(ctx, userID, fresh.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("shredded file restored: %v", err)
	}
	var keys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM purged_files`).Scan(&keys); err != nil || keys != 0 {
		t.Fatalf("file key still stored: %d %v", keys, err)
	}
	if err := svc.ShredPurged(ctx, userID, fresh.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("shredding twice: %v", err)
	}

	// 早就上传的：Telegram 不让删，分块留着，但密钥照样销毁
	old := purged("old.jpg")
	if _, err := pool.Exec(ctx, `UPDATE purged_files SET parts = (SELECT jsonb_agg(p || jsonb_build_object(
		'created_at', now() - interval '72 hours')) FROM jsonb_array_elements(parts) p) WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	gone := deleteFails{primary} // 万一去删了也只会报错，不算失败
	svc.driver = gone
	if err := svc.ShredPurged(ctx, userID, old.ID); err != nil {
		t.Fatalf("shred old: %v", err)
	}
	svc.driver = primary
	if n := countFiles(t, primaryDir) + countFiles(t, backupDir); n != 6 {
		t.Fatalf("old parts: %d, want 6 left in the channels", n)
	}
	if list, _ := store.ListPurged(ctx, userID, 100, 0); len(list) != 0 {
		t.Fatalf("still listed: %+v", list)
	}

	// 全部彻底删除
	purged("a.jpg")
	purged("b.jpg")
	n, err := svc.ShredAllPurged(ctx, userID)
	if err != nil || n != 2 {
		t.Fatalf("shred all: %d %v", n, err)
	}
	if list, _ := store.ListPurged(ctx, userID, 100, 0); len(list) != 0 {
		t.Fatalf("still listed after shred all: %+v", list)
	}
}
