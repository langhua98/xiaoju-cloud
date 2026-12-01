package thumb

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func mkBox(typ string, payload []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	return append(append(b, typ...), payload...)
}

func TestFindHoov(t *testing.T) {
	ftyp := mkBox("ftyp", []byte("qt  \x00\x00\x00\x00"))
	hoov := mkBox("hoov", make([]byte, 20))
	mdat := mkBox("mdat", []byte("frames"))
	moov := mkBox("moov", make([]byte, 12))
	file := slices.Concat(ftyp, hoov, mdat, moov)
	at := int64(len(ftyp) + 4)

	got, err := findHoov(bytes.NewReader(file))
	if err != nil || !slices.Equal(got, []int64{at}) {
		t.Fatalf("findHoov = %v, %v; want [%d]", got, err, at)
	}
	// 没有真正的 moov 时不动它
	if got, err := findHoov(bytes.NewReader(slices.Concat(ftyp, hoov, mdat))); err != nil || got != nil {
		t.Fatalf("without moov: findHoov = %v, %v; want nil", got, err)
	}
	// 普通文件没有 hoov
	if got, err := findHoov(bytes.NewReader(slices.Concat(ftyp, mdat, moov))); err != nil || len(got) != 0 {
		t.Fatalf("plain file: findHoov = %v, %v; want none", got, err)
	}

	want := slices.Clone(file)
	copy(want[at:], "free")
	// 一次读 3 个字节，让 "hoov" 跨两次读取
	r := &hoovAsFree{ReadSeeker: bytes.NewReader(file), at: got}
	var out []byte
	buf := make([]byte, 3)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(out, want) {
		t.Fatalf("read %q, want %q", out, want)
	}
	// Seek 到 hoov 中间再读（ffmpeg 会带 Range 跳着读）
	if _, err := r.Seek(at+2, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b2 := make([]byte, 4)
	if _, err := io.ReadFull(r, b2); err != nil || string(b2[:2]) != "ee" {
		t.Fatalf("after seek read %q, %v; want \"ee..\"", b2, err)
	}
}

// withHoov 照 iPhone 的样子在 ftyp 后面插一个 hoov（里面是旧的 mvhd，没有轨道），
// 并把真正 moov 里 stco 的偏移挪过去，让文件本身仍然正确。
func withHoov(t *testing.T, in, out string) {
	t.Helper()
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var ftypEnd, moovAt, moovLen int
	for off := 0; off+8 <= len(b); {
		size := int(binary.BigEndian.Uint32(b[off:]))
		switch string(b[off+4 : off+8]) {
		case "ftyp":
			ftypEnd = off + size
		case "moov":
			moovAt, moovLen = off, size
		}
		if size < 8 {
			t.Fatalf("bad box at %d", off)
		}
		off += size
	}
	if ftypEnd == 0 || moovLen == 0 || moovAt < ftypEnd {
		t.Fatalf("sample is not ftyp … moov (moov at %d)", moovAt)
	}
	moov := slices.Clone(b[moovAt : moovAt+moovLen])
	i := bytes.Index(moov, []byte("mvhd"))
	mvhd := moov[i-4 : i-4+int(binary.BigEndian.Uint32(moov[i-4:]))]
	hoov := mkBox("hoov", mvhd)
	j := bytes.Index(moov, []byte("stco"))
	if j < 0 {
		t.Fatal("sample has no stco")
	}
	n := int(binary.BigEndian.Uint32(moov[j+8:]))
	for k := 0; k < n; k++ {
		p := moov[j+12+4*k:]
		binary.BigEndian.PutUint32(p, binary.BigEndian.Uint32(p)+uint32(len(hoov)))
	}
	file := slices.Concat(b[:ftypEnd], hoov, b[ftypEnd:moovAt], moov, b[moovAt+moovLen:])
	if err := os.WriteFile(out, file, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVideoHoov(t *testing.T) {
	tail := sample(t, "tail.mov", "-f", "lavfi", "-i", "testsrc=size=360x640:rate=25:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p")
	in := filepath.Join(t.TempDir(), "hoov.mov")
	withHoov(t, tail, in)

	// 直接交给 ffmpeg 会失败：说明素材确实复现了问题
	ff, _ := exec.LookPath("ffmpeg")
	jpg := filepath.Join(t.TempDir(), "direct.jpg")
	if err := exec.Command(ff, "-nostdin", "-v", "error", "-i", in, "-frames:v", "1", "-y", jpg).Run(); err == nil {
		t.Fatal("ffmpeg read the hoov sample directly; the sample does not reproduce the problem")
	}

	res, err := New(t.TempDir()).Generate(context.Background(), fileSource(in))
	if err != nil {
		t.Fatal(err)
	}
	checkJPEG(t, res.JPEG)
	if d := res.Duration - 2*time.Second; d < -100*time.Millisecond || d > 100*time.Millisecond {
		t.Errorf("duration %v, want 2s", res.Duration)
	}
}
