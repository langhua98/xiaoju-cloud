package thumb

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 仓库里的 HEIC（不分块）：读出来的大小、裁切要对。
func TestParseHEICSingle(t *testing.T) {
	for name, want := range map[string]string{
		"sample.heic": "tile=1x1,crop=400:300:0:0,X",
		"taken.heic":  "tile=1x1,crop=64:64:0:0,crop=64:48:0:0,X", // 带 clap 裁切
	} {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		h, err := parseHEIC(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := h.filter("X"); got != want {
			t.Errorf("%s: filter %q, want %q", name, got, want)
		}
		if !bytes.HasPrefix(h.stream, startCode) {
			t.Errorf("%s: stream does not start with a start code", name)
		}
	}
}

// 截断、改坏的文件不能出错（panic），只能返回做不了。
func TestParseHEICGarbage(t *testing.T) {
	b, err := os.ReadFile("testdata/sample.heic")
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < len(b); n += 7 {
		parseHEIC(b[:n])
	}
	for i := 0; i < len(b); i += 3 {
		c := bytes.Clone(b)
		c[i] ^= 0xff
		parseHEIC(c)
	}
}

// iPhone 那样一格一格拼的 HEIC：2×2 块 512×512，裁成 1000×700，再逆时针转 90°（irot=1）。
// 每块用 libheif 的 heif-enc 编，自己拼成 grid；用 libheif 的 heif-convert 解一遍当标准答案，
// 再和这边（ffmpeg 拼）出来的比。
func TestHEICGridWithFFmpeg(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "heif-enc", "heif-convert"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	sh := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	src := filepath.Join(dir, "src.png")
	sh("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1000x700", "-frames:v", "1", src)
	var hvcc [][]byte
	var tiles [][]byte
	for r := 0; r < 2; r++ {
		for c := 0; c < 2; c++ {
			png := filepath.Join(dir, fmt.Sprintf("t%d%d.png", r, c))
			sh("ffmpeg", "-v", "error", "-i", src, "-vf", fmt.Sprintf("pad=1024:1024,crop=512:512:%d:%d", c*512, r*512), png)
			out := filepath.Join(dir, fmt.Sprintf("t%d%d.heic", r, c))
			sh("heif-enc", "-q", "90", "-o", out, png)
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			h, d := tileParts(t, b)
			hvcc, tiles = append(hvcc, h), append(tiles, d)
		}
	}
	file := buildGrid(hvcc, tiles, 2, 2, 512, 1000, 700, 1)
	path := filepath.Join(dir, "grid.heic")
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}

	// 标准答案
	ref := filepath.Join(dir, "ref.png")
	sh("heif-convert", path, ref)
	refImg := filepath.Join(dir, "ref.jpg")
	sh("ffmpeg", "-v", "error", "-i", ref, "-q:v", "2", refImg)

	g := New(dir)
	g.vips = "" // 只用 ffmpeg（Windows 上 vips 解不开 HEIC 时也是走这条路）
	if !g.Supported("image/heic") {
		t.Fatal("HEIC should be supported with ffmpeg only")
	}
	prev, err := g.Preview(context.Background(), fileSource(path))
	if err != nil {
		t.Fatal(err)
	}
	ours := filepath.Join(dir, "ours.jpg")
	os.WriteFile(ours, prev, 0o644)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(prev))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 700 || cfg.Height != 1000 {
		t.Fatalf("preview is %dx%d, want 700x1000 (cropped and rotated)", cfg.Width, cfg.Height)
	}
	if p := psnr(t, ours, refImg); p < 30 {
		t.Fatalf("preview differs from libheif: PSNR %.1f dB", p)
	}

	res, err := g.Generate(context.Background(), fileSource(path))
	if err != nil {
		t.Fatal(err)
	}
	checkJPEG(t, res.JPEG)

	// vips 在但是解不开（Windows 的情形）：照样出图
	g.vips = "false"
	if _, err := g.Generate(context.Background(), fileSource(path)); err != nil {
		t.Fatalf("fallback after vips fails: %v", err)
	}
}

func psnr(t *testing.T, a, b string) float64 {
	t.Helper()
	out, _ := exec.Command("ffmpeg", "-i", a, "-i", b, "-lavfi", "psnr", "-f", "null", "-").CombinedOutput()
	s := string(out)
	i := strings.Index(s, "average:")
	if i < 0 {
		t.Fatalf("no psnr: %s", s)
	}
	var v float64
	if strings.HasPrefix(s[i+8:], "inf") {
		return 100
	}
	fmt.Sscanf(s[i+8:], "%f", &v)
	return v
}

// tileParts 取出 heif-enc 编的单张 HEIC 里的 hvcC 和图像数据。
func tileParts(t *testing.T, file []byte) (hvcc, data []byte) {
	t.Helper()
	meta, _ := heifFind(heifBoxes(file), "meta")
	inner := heifBoxes(meta.body[4:])
	iprp, _ := heifFind(inner, "iprp")
	ipco, _ := heifFind(heifBoxes(iprp.body), "ipco")
	h, ok := heifFind(heifBoxes(ipco.body), "hvcC")
	if !ok {
		t.Fatal("no hvcC")
	}
	locs, err := parseIloc(inner)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range locs {
		if l.method == 0 && len(l.extents) == 1 {
			e := l.extents[0]
			return h.body, file[l.base+e.off : l.base+e.off+e.n]
		}
	}
	t.Fatal("no tile data")
	return nil, nil
}

// buildGrid 拼一个 grid HEIC：项 1 是 grid（主图），项 2… 是各块（hvc1，隐藏）。
func buildGrid(hvcc, tiles [][]byte, cols, rows, tile, w, h int, irot byte) []byte {
	be16 := func(v int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(v)) }
	be32 := func(v int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(v)) }
	box := func(typ string, parts ...[]byte) []byte {
		body := bytes.Join(parts, nil)
		return append(append(be32(8+len(body)), typ...), body...)
	}
	full := func(v, flags int) []byte {
		return append([]byte{byte(v)}, byte(flags>>16), byte(flags>>8), byte(flags))
	}
	n := len(tiles)

	build := func(mdatData int) []byte {
		var infes [][]byte
		infes = append(infes, box("infe", full(2, 0), be16(1), be16(0), []byte("grid"), []byte{0}))
		for i := 0; i < n; i++ {
			infes = append(infes, box("infe", full(2, 1), be16(2+i), be16(0), []byte("hvc1"), []byte{0}))
		}
		refs := [][]byte{be16(1), be16(n)}
		for i := 0; i < n; i++ {
			refs = append(refs, be16(2+i))
		}
		// 属性：每块一个 hvcC（下标 1…n），然后块的 ispe、主图的 ispe、irot
		var props [][]byte
		for _, c := range hvcc {
			props = append(props, box("hvcC", c))
		}
		tileIspe, mainIspe, rot := n+1, n+2, n+3
		props = append(props, box("ispe", full(0, 0), be32(tile), be32(tile)))
		props = append(props, box("ispe", full(0, 0), be32(w), be32(h)))
		props = append(props, box("irot", []byte{irot}))
		ipma := [][]byte{full(0, 0), be32(1 + n), be16(1), {2, byte(mainIspe), byte(rot)}}
		for i := 0; i < n; i++ {
			ipma = append(ipma, be16(2+i), []byte{2, 0x80 | byte(1+i), byte(tileIspe)})
		}
		grid := []byte{0, 0, byte(rows - 1), byte(cols - 1)}
		grid = append(append(grid, be16(w)...), be16(h)...)
		iloc := [][]byte{full(1, 0), {0x44, 0x00}, be16(1 + n), be16(1), be16(1), be16(0), be16(1), be32(0), be32(len(grid))}
		off := mdatData
		for i, d := range tiles {
			iloc = append(iloc, be16(2+i), be16(0), be16(0), be16(1), be32(off), be32(len(d)))
			off += len(d)
		}
		meta := box("meta", full(0, 0),
			box("hdlr", full(0, 0), be32(0), []byte("pict"), make([]byte, 12), []byte{0}),
			box("pitm", full(0, 0), be16(1)),
			box("iinf", append(full(0, 0), be16(1+n)...), bytes.Join(infes, nil)),
			box("iref", full(0, 0), box("dimg", refs...)),
			box("iprp", box("ipco", props...), box("ipma", ipma...)),
			box("iloc", iloc...),
			box("idat", grid))
		ftyp := box("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
		return append(append(ftyp, meta...), box("mdat", bytes.Join(tiles, nil))...)
	}
	first := build(0)
	head := len(first) - (8 + len(bytes.Join(tiles, nil)))
	return build(head + 8)
}
