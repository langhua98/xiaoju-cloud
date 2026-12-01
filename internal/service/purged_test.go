package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// deleteFails 删分块时报错（Telegram 不让 Bot 删 48 小时以前的消息）。
type deleteFails struct{ storage.Driver }

func (deleteFails) Delete(context.Context, []storage.Location) error {
	return storage.ErrUndeletable
}

// 永久删除只是从目录里拿掉：两个频道里的分块都留着，对账也不当残块删，以后能原样找回来。
func TestPurgeKeepsDataAndRestores(t *testing.T) {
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
	userID, _ := store.EnsureUser(ctx, "purged-test")
	primaryDir, backupDir := t.TempDir(), t.TempDir()
	primary, _ := local.New(primaryDir)
	backup, _ := local.New(backupDir)
	master, _ := crypto.NewKey()
	opts := Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: slog.New(slog.DiscardHandler), Backup: backup}
	// 存储端删不了也照样能永久删除（根本不去删）
	svc := New(store, deleteFails{primary}, opts)

	folder, err := store.CreateFolder(ctx, userID, nil, "相册")
	if err != nil {
		t.Fatal(err)
	}
	data := randBytes(2500) // 3 块
	f, err := svc.Upload(ctx, UploadRequest{UserID: userID, ParentID: &folder.ID, Name: "a.jpg", Body: bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncBackupOnce(ctx); err != nil {
		t.Fatal(err)
	}
	parts, _ := store.ListParts(ctx, f.ID)
	if err := store.Trash(ctx, userID, f.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Purge(ctx, userID, f.ID); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := store.Get(ctx, userID, f.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("purged file still in the folder tree: %v", err)
	}
	purged, err := store.ListPurged(ctx, userID, 100, 0)
	if err != nil || len(purged) != 1 || purged[0].ID != f.ID || purged[0].Path != "/相册" || purged[0].Size != 2500 {
		t.Fatalf("purged list: %+v %v", purged, err)
	}

	// 分块都还在；放了很久以后对账也不当残块删
	old := time.Now().Add(-72 * time.Hour)
	for _, p := range parts {
		for _, path := range []string{
			filepath.Join(primaryDir, strconv.FormatInt(p.MessageID, 10)),
			filepath.Join(backupDir, strconv.FormatInt(*p.BackupMessageID, 10)),
		} {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatalf("part must stay in storage: %v", err)
			}
		}
	}
	plain := New(store, primary, opts)
	rep, err := plain.Reconcile(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Primary.Orphans) != 0 || len(rep.Backup.Orphans) != 0 {
		t.Fatalf("parts of a purged file treated as orphans: %+v / %+v", rep.Primary.Orphans, rep.Backup.Orphans)
	}
	if n := countFiles(t, primaryDir); n != len(parts) {
		t.Fatalf("primary parts after reconcile: %d, want %d", n, len(parts))
	}

	// 原处又有了同名的：找回时改名
	if _, err := svc.Upload(ctx, UploadRequest{UserID: userID, ParentID: &folder.ID, Name: "a.jpg", Body: bytes.NewReader([]byte("new"))}); err != nil {
		t.Fatal(err)
	}
	back, err := svc.RestorePurged(ctx, userID, f.ID)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if back.ID != f.ID || back.Name != "a (恢复).jpg" || back.ParentID == nil || *back.ParentID != folder.ID || back.TrashedAt != nil {
		t.Fatalf("restored: %+v", back)
	}
	_, rd, err := svc.Open(ctx, userID, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rd)
	if !bytes.Equal(got, data) {
		t.Fatal("restored file reads back wrong")
	}
	after, _ := store.ListParts(ctx, f.ID)
	if len(after) != len(parts) || !after[0].HasBackup() {
		t.Fatalf("restored parts: %d (backup %v)", len(after), len(after) > 0 && after[0].HasBackup())
	}
	if left, _ := store.ListPurged(ctx, userID, 100, 0); len(left) != 0 {
		t.Fatalf("restored file still listed as purged: %+v", left)
	}
	if _, err := svc.RestorePurged(ctx, userID, f.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("restoring twice: %v", err)
	}

	// 文件夹整个永久删除：里面的文件都能找回，文件夹不在了就放根目录
	if err := store.Trash(ctx, userID, folder.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Purge(ctx, userID, folder.ID); err != nil {
		t.Fatalf("purge folder: %v", err)
	}
	if list, _ := store.ListPurged(ctx, userID, 100, 0); len(list) != 2 {
		t.Fatalf("files purged with the folder: %+v", list)
	}
	back, err = svc.RestorePurged(ctx, userID, f.ID)
	if err != nil || back.ParentID != nil {
		t.Fatalf("restore after the folder is gone: %+v %v", back, err)
	}
}
