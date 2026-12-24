package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/db"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
	"github.com/langhua98/xiaoju-cloud/migrations"
)

// 集成测试：需要 PostgreSQL，设置 XIAOJU_TEST_DATABASE_URL 后运行。
func TestBackupIntegration(t *testing.T) {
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
	userID, err := store.EnsureUser(ctx, "backup-test")
	if err != nil {
		t.Fatal(err)
	}
	primaryDir, backupDir := t.TempDir(), t.TempDir()
	primary, _ := local.New(primaryDir)
	backup, _ := local.New(backupDir)
	master, _ := crypto.NewKey()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts := Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log}

	upload := func(svc *Service, name string, data []byte) *meta.File {
		t.Helper()
		f, err := svc.Upload(ctx, UploadRequest{UserID: userID, Name: name, Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	read := func(svc *Service, id meta.File) []byte {
		t.Helper()
		_, r, err := svc.Open(ctx, userID, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	status := func(svc *Service) BackupStatus {
		t.Helper()
		st, err := svc.BackupStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// 1. 启用备份之前上传的旧文件：没有备份
	plainOld := randBytes(2500)
	noBackup := New(store, primary, opts)
	old := upload(noBackup, "old.bin", plainOld)
	if st := status(noBackup); st.Enabled || st.Parts != 3 || st.BackedUp != 0 {
		t.Fatalf("before backup: %+v", st)
	}

	// 2. 启用备份后上传：只等主存储写完，叫醒后台同步去备份
	optsB := opts
	optsB.Backup = backup
	svc := New(store, primary, optsB)
	plainNew := randBytes(1500)
	fresh := upload(svc, "new.bin", plainNew)
	parts, _ := store.ListParts(ctx, fresh.ID)
	for _, p := range parts {
		if p.HasBackup() {
			t.Fatalf("new upload part %d was backed up inline", p.PartNo)
		}
	}
	select {
	case <-svc.backupKick:
	default:
		t.Fatal("upload did not wake the backup sync")
	}

	// 3. 后台同步补齐旧文件和新文件
	if n, err := svc.SyncBackupOnce(ctx); err != nil || n != 5 {
		t.Fatalf("sync: copied %d, err %v", n, err)
	}
	if st := status(svc); !st.Enabled || st.Parts != 5 || st.BackedUp != 5 || st.BackedBytes != 4000 {
		t.Fatalf("after sync: %+v", st)
	}
	if n, _ := svc.SyncBackupOnce(ctx); n != 0 {
		t.Fatalf("second sync copied %d", n)
	}

	// 4. 主存储的数据全部丢失后，从备份读取
	removeAll(t, primaryDir)
	if got := read(svc, *old); !bytes.Equal(got, plainOld) {
		t.Fatal("old file not readable from backup")
	}
	if got := read(svc, *fresh); !bytes.Equal(got, plainNew) {
		t.Fatal("new file not readable from backup")
	}

	// 5. 主存储数据被篡改时，同步拒绝写入备份
	tampered := upload(noBackup, "tampered.bin", randBytes(500))
	tp, _ := store.ListParts(ctx, tampered.ID)
	path := filepath.Join(primaryDir, strconv.FormatInt(tp[0].MessageID, 10))
	b, _ := os.ReadFile(path)
	b[0] ^= 0xff
	os.WriteFile(path, b, 0o600)
	if n, err := svc.SyncBackupOnce(ctx); err == nil || n != 0 {
		t.Fatalf("tampered sync: copied %d, err %v", n, err)
	}
	if tp, _ = store.ListParts(ctx, tampered.ID); tp[0].HasBackup() {
		t.Fatal("tampered part must not be marked as backed up")
	}

	// 6. 永久删除不删备份（也不删主存储）：只从目录里拿掉，以后还能找回
	before := countFiles(t, backupDir)
	if err := svc.Purge(ctx, userID, fresh.ID); err != nil {
		t.Fatal(err)
	}
	if after := countFiles(t, backupDir); after != before {
		t.Fatalf("backup files after purge: %d, want %d (kept)", after, before)
	}

	// 7. 主存储和备份一起写；主存储写到一半失败：上传失败，两边已经写进去的分块都删掉
	before = countFiles(t, backupDir)
	beforePrimary := countFiles(t, primaryDir)
	// 写失败会再试几次（putRetryDelays）：这里主存储一直坏着，不用等
	delays := putRetryDelays
	putRetryDelays = nil
	defer func() { putRetryDelays = delays }()
	flaky := New(store, &failingDriver{Driver: primary, failAt: 2}, optsB)
	if _, err := flaky.Upload(ctx, UploadRequest{UserID: userID, Name: "flaky.bin", Body: bytes.NewReader(randBytes(2500))}); err == nil {
		t.Fatal("upload must fail when the primary storage fails")
	}
	if got := countFiles(t, backupDir); got != before {
		t.Fatalf("backup parts left after a failed upload: %d, want %d", got, before)
	}
	if got := countFiles(t, primaryDir); got != beforePrimary {
		t.Fatalf("primary parts left after a failed upload: %d, want %d", got, beforePrimary)
	}
}

// failingDriver 从第 failAt 次写入起都失败（failFor 大于 0 时只失败这么多次，之后恢复）。
type failingDriver struct {
	storage.Driver
	puts, failAt, failFor int
}

func (d *failingDriver) Put(ctx context.Context, req storage.PutRequest) (storage.Location, error) {
	if d.puts++; d.puts >= d.failAt && (d.failFor == 0 || d.puts < d.failAt+d.failFor) {
		io.Copy(io.Discard, req.Body)
		return storage.Location{}, errors.New("primary storage unavailable")
	}
	return d.Driver.Put(ctx, req)
}

// isolatedDB 在独立的 schema 里运行测试：备份同步会扫描全库缺少备份的分块，
// 不能和其他并行运行的集成测试共用表。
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

func removeAll(t *testing.T, dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// countFiles 统计本地驱动目录里的分块文件数（不含 .name 旁路文件）
func countFiles(t *testing.T, dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if _, err := strconv.ParseInt(e.Name(), 10, 64); err == nil {
			n++
		}
	}
	return n
}

func TestDriveStatsIntegration(t *testing.T) {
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
	userID, _ := store.EnsureUser(ctx, "stats-test")
	primary, _ := local.New(t.TempDir())
	backup, _ := local.New(t.TempDir())
	master, _ := crypto.NewKey()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	noBackup := New(store, primary, Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log})
	withBackup := New(store, primary, Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log, Backup: backup})

	put := func(svc *Service, parent *meta.File, name, mime string, size int) {
		t.Helper()
		req := UploadRequest{UserID: userID, Name: name, Mime: mime, Body: bytes.NewReader(randBytes(size))}
		if parent != nil {
			req.ParentID = &parent.ID
		}
		if _, err := svc.Upload(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	album, _ := store.CreateFolder(ctx, userID, nil, "相册")
	trash, _ := store.CreateFolder(ctx, userID, nil, "旧东西")

	put(withBackup, album, "a.jpg", "image/jpeg", 1500)       // 照片（MIME），2 块，已备份
	put(withBackup, album, "IMG_0001.HEIC", "", 300)          // 照片（扩展名）
	if _, err := withBackup.SyncBackupOnce(ctx); err != nil { // 上传只写主存储，后台同步补上备份
		t.Fatal(err)
	}
	put(noBackup, album, "clip.MOV", "application/octet-stream", 2000) // 视频（扩展名），未备份
	put(noBackup, nil, "notes.txt", "text/plain", 10)                  // 其他，未备份
	put(withBackup, nil, "empty.bin", "", 0)                           // 其他，空文件算已备份
	put(withBackup, trash, "gone.jpg", "image/jpeg", 100)              // 在回收站文件夹里，不计入
	if err := store.Trash(ctx, userID, trash.ID); err != nil {
		t.Fatal(err)
	}

	st, err := store.DriveStats(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	want := meta.DriveStats{
		Folders: 1, Files: 5, Photos: 2, Videos: 1, Others: 2,
		Bytes: 1500 + 300 + 2000 + 10, PhotoBytes: 1800, VideoBytes: 2000, BackedUpFiles: 3,
		Documents: 1, DocumentBytes: 10, // notes.txt；empty.bin 是真正的其他
	}
	if st != want {
		t.Fatalf("stats = %+v\nwant    %+v", st, want)
	}
}

// multiBot 假装是有几个 Bot 的备份频道，记下同时有几个分块在写
type multiBot struct {
	storage.Driver
	bots      int
	mu        sync.Mutex
	cur, most int
}

func (m *multiBot) Bots() int { return m.bots }

func (m *multiBot) Put(ctx context.Context, req storage.PutRequest) (storage.Location, error) {
	m.mu.Lock()
	m.cur++
	m.most = max(m.most, m.cur)
	m.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	defer func() {
		m.mu.Lock()
		m.cur--
		m.mu.Unlock()
	}()
	return m.Driver.Put(ctx, req)
}

func TestBackupSyncUsesEveryBot(t *testing.T) {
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
	userID, err := store.EnsureUser(ctx, "backup-bots")
	if err != nil {
		t.Fatal(err)
	}
	primary, _ := local.New(t.TempDir())
	inner, _ := local.New(t.TempDir())
	backup := &multiBot{Driver: inner, bots: 3}
	master, _ := crypto.NewKey()
	svc := New(store, primary, Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Backup: backup})
	if _, err := svc.Upload(ctx, UploadRequest{UserID: userID, Name: "a.bin", Body: bytes.NewReader(randBytes(6000))}); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.SyncBackupOnce(ctx); err != nil || n != 6 {
		t.Fatalf("sync: copied %d, err %v", n, err)
	}
	if backup.most != 3 {
		t.Fatalf("copied %d parts at once, want 3 (one per bot)", backup.most)
	}
}

// copier 在本地驱动上模拟「在存储端直接复制」（Telegram 的转发）：从主存储读出来写进备份，记下用了几次。
// fail 时像备份 Bot 不在主频道里那样报错；corrupt 时复制出的内容是坏的。
type copier struct {
	storage.Driver
	from    storage.Driver
	mu      sync.Mutex
	calls   int
	fail    bool
	corrupt bool
}

func (c *copier) Copy(ctx context.Context, src storage.Location) (storage.Location, int64, error) {
	c.mu.Lock()
	c.calls++
	fail, corrupt := c.fail, c.corrupt
	c.mu.Unlock()
	if fail {
		return storage.Location{}, 0, errors.New("source channel not visible to this bot")
	}
	r, err := c.from.ReadRange(ctx, src, 0, 1<<30)
	if err != nil {
		return storage.Location{}, 0, err
	}
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		return storage.Location{}, 0, err
	}
	if corrupt {
		b[0] ^= 0xff
	}
	loc, err := c.Put(ctx, storage.PutRequest{Name: "copy", Body: bytes.NewReader(b), Size: int64(len(b))})
	return loc, int64(len(b)), err
}

func TestBackupCopyInStorage(t *testing.T) {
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
	userID, _ := store.EnsureUser(ctx, "copy-test")
	primary, _ := local.New(t.TempDir())
	backupDir, _ := local.New(t.TempDir())
	cp := &copier{Driver: backupDir, from: primary}
	master, _ := crypto.NewKey()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(store, primary, Options{MasterKey: master, PartSize: 1000, TempDir: t.TempDir(), Log: log, Backup: cp})
	upload := func(n int) *meta.File {
		t.Helper()
		f, err := svc.Upload(ctx, UploadRequest{UserID: userID, Name: "f" + strconv.Itoa(n), Body: bytes.NewReader(randBytes(n))})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// 1. 能直接复制：全部用复制，内容核对通过
	upload(2500)
	if n, err := svc.SyncBackupOnce(ctx); err != nil || n != 3 {
		t.Fatalf("sync: copied %d, err %v", n, err)
	}
	if cp.calls != 3 {
		t.Fatalf("copy used %d times, want 3", cp.calls)
	}

	// 2. 复制出的内容不对：那份不算，改用下载再上传，备份照样是对的
	cp.corrupt = true
	f := upload(500)
	if n, err := svc.SyncBackupOnce(ctx); err != nil || n != 1 {
		t.Fatalf("corrupt copy: copied %d, err %v", n, err)
	}
	ps, _ := store.ListParts(ctx, f.ID)
	r, err := cp.ReadRange(ctx, storage.Location{ChannelID: *ps[0].BackupChannelID, MessageID: *ps[0].BackupMessageID}, 0, ps[0].Size)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if sum := sha256.Sum256(got); !bytes.Equal(sum[:], ps[0].SHA256) {
		t.Fatal("backup after a corrupt copy is wrong")
	}

	// 3. 复制不了：改用下载再上传，之后一段时间不再试复制
	cp.corrupt, cp.fail = false, true
	cp.calls = 0
	svc.copyOff.Store(0)
	upload(1500)
	if n, err := svc.SyncBackupOnce(ctx); err != nil || n != 2 {
		t.Fatalf("fallback sync: copied %d, err %v", n, err)
	}
	if cp.calls != 1 {
		t.Fatalf("copy tried %d times after failing, want 1", cp.calls)
	}
}
