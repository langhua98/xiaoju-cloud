package relay

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/storage"
	"github.com/langhua98/xiaoju-cloud/internal/storage/local"
)

// 手机传密文给中转：一块分几次传、断了问进度接着传、收齐了写进存储并给收据；收据改了就不认。
func TestRelayUpload(t *testing.T) {
	const token = "admin"
	drv, _ := local.New(t.TempDir())
	rs := httptest.NewServer(New(Options{AdminToken: token, MasterKey: make([]byte, 32), Driver: drv, TempDir: t.TempDir()}).Handler())
	defer rs.Close()

	data := make([]byte, 2500)
	rand.Read(data)
	tk := UploadTicket{File: uuid.New(), Size: int64(len(data)), PartSize: 1000, Expires: time.Now().Add(time.Hour).Unix()}
	url := func(part int, extra string) string {
		return fmt.Sprintf("%s/ru/%s/%d?%s%s", rs.URL, tk.File, part, tk.Query(token), extra)
	}
	put := func(part int, offset int, body []byte) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest("PUT", url(part, fmt.Sprintf("&offset=%d", offset)), bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, b
	}

	// 通行证不对
	bad := tk
	bad.Size++
	req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/ru/%s/0?%s", rs.URL, tk.File, bad.Query("other")), bytes.NewReader(data[:1000]))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad ticket: %d", resp.StatusCode)
	}
	// 第 3 块（最后一块 500 字节）超出范围
	if code, _ := put(3, 0, data[:10]); code != http.StatusBadRequest {
		t.Fatalf("part out of range: %d", code)
	}

	var receipts []Receipt
	for part := 0; part < 3; part++ {
		chunk := data[part*1000 : min(len(data), (part+1)*1000)]
		// 先传一半
		half := len(chunk) / 2
		if code, b := put(part, 0, chunk[:half]); code != http.StatusAccepted {
			t.Fatalf("part %d first half: %d %s", part, code, b)
		}
		// 接错了位置：告诉手机实际收到多少
		if code, b := put(part, 0, chunk[:half]); code != http.StatusConflict || !bytes.Contains(b, []byte(fmt.Sprintf(`"offset":%d`, half))) {
			t.Fatalf("part %d wrong offset: %d %s", part, code, b)
		}
		resp, _ := http.Get(url(part, ""))
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !bytes.Contains(b, []byte(fmt.Sprintf(`"offset":%d`, half))) {
			t.Fatalf("part %d status: %s", part, b)
		}
		code, b := put(part, half, chunk[half:])
		if code != http.StatusOK {
			t.Fatalf("part %d rest: %d %s", part, code, b)
		}
		var rc Receipt
		json.Unmarshal(b, &rc)
		sum := sha256.Sum256(chunk)
		if !rc.Valid(token) || rc.Part != part || rc.Size != int64(len(chunk)) || rc.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("part %d receipt %+v", part, rc)
		}
		r, _ := drv.ReadRange(t.Context(), storage.Location{ChannelID: rc.ChannelID, MessageID: rc.MessageID}, 0, rc.Size)
		got, _ := io.ReadAll(r)
		r.Close()
		if !bytes.Equal(got, chunk) {
			t.Fatalf("part %d stored wrong bytes", part)
		}
		receipts = append(receipts, rc)
	}
	forged := receipts[0]
	forged.MessageID++
	if forged.Valid(token) || !receipts[0].Valid(token) || receipts[0].Valid("other") {
		t.Fatal("receipt signature check")
	}
}
