package thumb

// HEIC 交给 ffmpeg 做：Windows 版的 vips（build-win64-mxe）没带 HEVC 解码器（libde265，专利原因），
// iPhone 的照片它一张都解不开。ffmpeg 自己就能解 HEVC，但 iPhone 的 HEIC 是一格一格拼起来的
// （一张 4032×3024 的照片是 8×6 块 512×512 的小图，叫 grid），老版本 ffmpeg 不认这种拼法。
// 所以这里自己读 HEIC 的盒子：找出主图是哪几块、每块的 HEVC 数据和参数集，接成一条 Annex-B 码流，
// ffmpeg 逐块解出来，用 tile 滤镜按行列拼回去，裁掉补齐的边，再按 irot / imir 转正。

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
)

const (
	heicMaxTiles = 1024 // 一张照片最多多少块（4800 万像素 iPhone 照片是 12×9 = 108 块）
	heicMaxSide  = 1 << 15
)

var errHEIC = fmt.Errorf("%w: unsupported HEIC layout", ErrNoThumbnail)

// heicImage 是主图拼起来需要的东西。
type heicImage struct {
	cols, rows    int
	width, height int      // 拼好、裁掉补边以后的大小（转正之前）
	filters       []string // irot / imir 对应的 ffmpeg 滤镜，按文件里的顺序
	stream        []byte   // 每一块：参数集 + 这一块的数据，Annex-B
}

type heifBox struct {
	typ  string
	body []byte // 盒子内容（不含头）
}

// heifBoxes 切出 b 里一层的盒子。
func heifBoxes(b []byte) []heifBox {
	var out []heifBox
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b))
		typ := string(b[4:8])
		hdr := uint64(8)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return out
			}
			size, hdr = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < hdr || size > uint64(len(b)) {
			return out
		}
		out = append(out, heifBox{typ, b[hdr:size]})
		b = b[size:]
	}
	return out
}

func heifFind(bs []heifBox, typ string) (heifBox, bool) {
	for _, b := range bs {
		if b.typ == typ {
			return b, true
		}
	}
	return heifBox{}, false
}

// reader 按大端读整数，读过头就记下错误、之后都返回 0。
type reader struct {
	b   []byte
	p   int
	bad bool
}

func (r *reader) n(size int) uint64 {
	if size == 0 {
		return 0
	}
	if r.bad || size < 0 || r.p+size > len(r.b) {
		r.bad = true
		return 0
	}
	var v uint64
	for _, c := range r.b[r.p : r.p+size] {
		v = v<<8 | uint64(c)
	}
	r.p += size
	return v
}

func (r *reader) bytes(n int) []byte {
	if r.bad || n < 0 || r.p+n > len(r.b) {
		r.bad = true
		return nil
	}
	v := r.b[r.p : r.p+n]
	r.p += n
	return v
}

type heifExtent struct{ off, n uint64 }

type heifLoc struct {
	method  uint64 // 0 = 在文件里，1 = 在 idat 里
	base    uint64
	extents []heifExtent
}

// parseHEIC 读出主图怎么拼。不是 HEVC（比如 AVIF）、或者用了别的拼法时返回 errHEIC。
func parseHEIC(file []byte) (*heicImage, error) {
	meta, ok := heifFind(heifBoxes(file), "meta")
	if !ok || len(meta.body) < 4 {
		return nil, errHEIC
	}
	inner := heifBoxes(meta.body[4:]) // meta 是 full box

	// pitm：主图是哪一项
	pitm, ok := heifFind(inner, "pitm")
	if !ok || len(pitm.body) < 6 {
		return nil, errHEIC
	}
	pr := &reader{b: pitm.body}
	primary := uint32(pr.n(1))
	pr.n(3)
	if primary == 0 {
		primary = uint32(pr.n(2))
	} else {
		primary = uint32(pr.n(4))
	}

	// iinf：每一项的类型
	types := map[uint32]string{}
	if iinf, ok := heifFind(inner, "iinf"); ok && len(iinf.body) >= 6 {
		skip := 6
		if iinf.body[0] != 0 {
			skip = 8
		}
		if skip <= len(iinf.body) {
			for _, e := range heifBoxes(iinf.body[skip:]) {
				r := &reader{b: e.body}
				if e.typ != "infe" {
					continue
				}
				v := r.n(1)
				r.n(3)
				var id uint32
				switch {
				case v == 2:
					id = uint32(r.n(2))
				case v >= 3:
					id = uint32(r.n(4))
				default:
					continue
				}
				r.n(2) // protection index
				if t := r.bytes(4); !r.bad {
					types[id] = string(t)
				}
			}
		}
	}

	// iloc：每一项的数据在哪
	locs, err := parseIloc(inner)
	if err != nil {
		return nil, err
	}
	var idat []byte
	if b, ok := heifFind(inner, "idat"); ok {
		idat = b.body
	}
	data := func(id uint32) ([]byte, bool) {
		l, ok := locs[id]
		if !ok || len(l.extents) == 0 {
			return nil, false
		}
		src := file
		if l.method == 1 {
			src = idat
		} else if l.method != 0 {
			return nil, false
		}
		var out []byte
		for _, e := range l.extents {
			s, n := l.base+e.off, e.n
			if n == 0 { // 长度 0 = 到结尾
				if s > uint64(len(src)) {
					return nil, false
				}
				n = uint64(len(src)) - s
			}
			if s > uint64(len(src)) || n > uint64(len(src))-s {
				return nil, false
			}
			if len(l.extents) == 1 {
				return src[s : s+n], true
			}
			out = append(out, src[s:s+n]...)
		}
		return out, true
	}

	// iprp：属性（ipco）和每一项用哪些属性（ipma）
	iprp, ok := heifFind(inner, "iprp")
	if !ok {
		return nil, errHEIC
	}
	pb := heifBoxes(iprp.body)
	ipco, ok1 := heifFind(pb, "ipco")
	if !ok1 {
		return nil, errHEIC
	}
	props := heifBoxes(ipco.body)
	assoc := map[uint32][]int{} // 项 → 属性下标（从 0 开始），按文件里的顺序
	for _, ipma := range pb {
		if ipma.typ != "ipma" {
			continue
		}
		r := &reader{b: ipma.body}
		v := r.n(1)
		flags := r.n(3)
		count := r.n(4)
		for i := uint64(0); i < count && !r.bad; i++ {
			var id uint32
			if v < 1 {
				id = uint32(r.n(2))
			} else {
				id = uint32(r.n(4))
			}
			k := int(r.n(1))
			for j := 0; j < k && !r.bad; j++ {
				var idx int
				if flags&1 != 0 {
					idx = int(r.n(2) & 0x7fff)
				} else {
					idx = int(r.n(1) & 0x7f)
				}
				if idx > 0 {
					assoc[id] = append(assoc[id], idx-1)
				}
			}
		}
	}
	prop := func(id uint32, typ string) (heifBox, bool) {
		for _, i := range assoc[id] {
			if i < len(props) && props[i].typ == typ {
				return props[i], true
			}
		}
		return heifBox{}, false
	}

	img := &heicImage{cols: 1, rows: 1}
	var tiles []uint32
	switch types[primary] {
	case "hvc1":
		tiles = []uint32{primary}
		ispe, ok := prop(primary, "ispe")
		if !ok {
			return nil, errHEIC
		}
		img.width, img.height = ispeSize(ispe)
	case "grid":
		g, ok := data(primary)
		if !ok {
			return nil, errHEIC
		}
		r := &reader{b: g}
		r.n(1) // version
		flags := r.n(1)
		img.rows, img.cols = int(r.n(1))+1, int(r.n(1))+1
		size := 2
		if flags&1 != 0 {
			size = 4
		}
		img.width, img.height = int(r.n(size)), int(r.n(size))
		if r.bad {
			return nil, errHEIC
		}
		tiles = dimgRefs(inner, primary)
		if len(tiles) != img.rows*img.cols {
			return nil, fmt.Errorf("%w: grid %dx%d has %d tiles", ErrNoThumbnail, img.cols, img.rows, len(tiles))
		}
	default:
		return nil, fmt.Errorf("%w: HEIC primary item is %q", ErrNoThumbnail, types[primary])
	}
	if len(tiles) > heicMaxTiles || img.width <= 0 || img.height <= 0 || img.width > heicMaxSide || img.height > heicMaxSide {
		return nil, errHEIC
	}

	for _, t := range tiles {
		if types[t] != "hvc1" {
			return nil, fmt.Errorf("%w: HEIC tile is %q", ErrNoThumbnail, types[t])
		}
		hvcc, ok := prop(t, "hvcC")
		if !ok {
			return nil, errHEIC
		}
		ps, lenSize, ok := hvccNALs(hvcc.body)
		if !ok {
			return nil, errHEIC
		}
		d, ok := data(t)
		if !ok {
			return nil, errHEIC
		}
		img.stream = append(img.stream, ps...)
		if img.stream, ok = appendAnnexB(img.stream, d, lenSize); !ok {
			return nil, errHEIC
		}
	}

	// 转正，按文件里的顺序（规定是 clap、irot、imir）：clap 是裁切，irot 是逆时针转 90° 的倍数，
	// imir 是镜像（0 = 左右翻，1 = 上下翻）
	w, h := img.width, img.height
	for _, i := range assoc[primary] {
		if i >= len(props) || len(props[i].body) < 1 {
			continue
		}
		switch v := props[i].body[0]; props[i].typ {
		case "clap":
			if c, ok := clapFilter(props[i].body, w, h); ok {
				img.filters = append(img.filters, c.filter)
				w, h = c.w, c.h
			}
		case "irot":
			switch v & 3 {
			case 1:
				img.filters = append(img.filters, "transpose=2") // 逆时针 90°
				w, h = h, w
			case 2:
				img.filters = append(img.filters, "hflip", "vflip")
			case 3:
				img.filters = append(img.filters, "transpose=1") // 顺时针 90°
				w, h = h, w
			}
		case "imir":
			if v&1 == 0 {
				img.filters = append(img.filters, "hflip")
			} else {
				img.filters = append(img.filters, "vflip")
			}
		}
	}
	return img, nil
}

type clap struct {
	filter string
	w, h   int
}

// clapFilter：clean aperture，以画面中心为基准的裁切框（宽、高、中心偏移都是分数）。
func clapFilter(b []byte, imgW, imgH int) (clap, bool) {
	r := &reader{b: b}
	var v [8]float64
	for i := range v {
		v[i] = float64(int32(r.n(4)))
	}
	if r.bad || v[1] == 0 || v[3] == 0 || v[5] == 0 || v[7] == 0 {
		return clap{}, false
	}
	cw, ch := v[0]/v[1], v[2]/v[3]
	left := float64(imgW-1)/2 + v[4]/v[5] - (cw-1)/2
	top := float64(imgH-1)/2 + v[6]/v[7] - (ch-1)/2
	w, hgt, x, y := int(cw+0.5), int(ch+0.5), int(left+0.5), int(top+0.5)
	if w <= 0 || hgt <= 0 || x < 0 || y < 0 || x+w > imgW || y+hgt > imgH {
		return clap{}, false
	}
	return clap{fmt.Sprintf("crop=%d:%d:%d:%d", w, hgt, x, y), w, hgt}, true
}

func ispeSize(b heifBox) (int, int) {
	r := &reader{b: b.body}
	r.n(4)
	w, h := int(r.n(4)), int(r.n(4))
	if r.bad {
		return 0, 0
	}
	return w, h
}

// dimgRefs：iref 里 from 这一项拼图用的各块，按顺序（先行后列）。
func dimgRefs(inner []heifBox, from uint32) []uint32 {
	iref, ok := heifFind(inner, "iref")
	if !ok || len(iref.body) < 4 {
		return nil
	}
	size := 2
	if iref.body[0] != 0 {
		size = 4
	}
	for _, ref := range heifBoxes(iref.body[4:]) {
		r := &reader{b: ref.body}
		id := uint32(r.n(size))
		k := int(r.n(2))
		if ref.typ != "dimg" || id != from {
			continue
		}
		out := make([]uint32, 0, k)
		for i := 0; i < k && !r.bad; i++ {
			out = append(out, uint32(r.n(size)))
		}
		if r.bad {
			return nil
		}
		return out
	}
	return nil
}

func parseIloc(inner []heifBox) (map[uint32]heifLoc, error) {
	iloc, ok := heifFind(inner, "iloc")
	if !ok {
		return nil, errHEIC
	}
	r := &reader{b: iloc.body}
	v := r.n(1)
	r.n(3)
	sizes := r.n(2)
	offSize, lenSize, baseSize := int(sizes>>12&15), int(sizes>>8&15), int(sizes>>4&15)
	idxSize := 0
	if v == 1 || v == 2 {
		idxSize = int(sizes & 15)
	}
	for _, s := range []int{offSize, lenSize, baseSize, idxSize} {
		if s != 0 && s != 4 && s != 8 {
			return nil, errHEIC
		}
	}
	idSize := 2
	if v == 2 {
		idSize = 4
	}
	count := r.n(idSize)
	out := map[uint32]heifLoc{}
	for i := uint64(0); i < count && !r.bad; i++ {
		id := uint32(r.n(idSize))
		var l heifLoc
		if v == 1 || v == 2 {
			l.method = r.n(2) & 15
		}
		r.n(2) // data_reference_index
		l.base = r.n(baseSize)
		n := int(r.n(2))
		for j := 0; j < n && !r.bad; j++ {
			r.n(idxSize)
			l.extents = append(l.extents, heifExtent{r.n(offSize), r.n(lenSize)})
		}
		out[id] = l
	}
	if r.bad {
		return nil, errHEIC
	}
	return out, nil
}

var startCode = []byte{0, 0, 0, 1}

// hvccNALs 从 hvcC 里取出参数集（VPS、SPS、PPS…），接成 Annex-B；顺便返回每个 NAL 前面长度字段的字节数。
func hvccNALs(b []byte) (annexB []byte, lenSize int, ok bool) {
	if len(b) < 23 {
		return nil, 0, false
	}
	lenSize = int(b[21]&3) + 1
	r := &reader{b: b, p: 23}
	arrays := int(b[22])
	for i := 0; i < arrays && !r.bad; i++ {
		r.n(1) // NAL 类型
		k := int(r.n(2))
		for j := 0; j < k && !r.bad; j++ {
			n := int(r.n(2))
			nal := r.bytes(n)
			if !r.bad {
				annexB = append(annexB, startCode...)
				annexB = append(annexB, nal...)
			}
		}
	}
	return annexB, lenSize, !r.bad && len(annexB) > 0
}

// appendAnnexB 把「长度 + NAL」的数据改成「起始码 + NAL」接到 dst 后面。
func appendAnnexB(dst, d []byte, lenSize int) ([]byte, bool) {
	r := &reader{b: d}
	for r.p < len(d) {
		n := int(r.n(lenSize))
		nal := r.bytes(n)
		if r.bad || n == 0 {
			return dst, false
		}
		dst = append(dst, startCode...)
		dst = append(dst, nal...)
	}
	return dst, true
}

// heicFilter：拼块、裁掉补边、转正，后面再接 final（缩小 / 裁成方形）。
func (h *heicImage) filter(final string) string {
	f := "tile=" + strconv.Itoa(h.cols) + "x" + strconv.Itoa(h.rows) + ",crop=" + strconv.Itoa(h.width) + ":" + strconv.Itoa(h.height) + ":0:0"
	for _, t := range h.filters {
		f += "," + t
	}
	return f + "," + final
}

// heicFFmpeg 用 ffmpeg 把 HEIC 主图拼好、转正，再接 final 滤镜，输出一张 JPEG（q 是 JPEG 质量，越小越清楚）。
func (g *Generator) heicFFmpeg(ctx context.Context, path, final, q string) ([]byte, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	img, err := parseHEIC(file)
	if err != nil {
		return nil, err
	}
	in, err := os.CreateTemp(g.tempDir, "xiaoju-heic-*.hevc")
	if err != nil {
		return nil, err
	}
	defer os.Remove(in.Name())
	_, err = in.Write(img.stream)
	if cerr := in.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	out, err := run(ctx, g.ffmpeg, "-nostdin", "-v", "error", "-protocol_whitelist", "file", "-f", "hevc", "-i", in.Name(),
		"-vf", img.filter(final), "-frames:v", "1", "-an", "-sn", "-q:v", q, "-f", "image2pipe", "-c:v", "mjpeg", "pipe:1")
	if err != nil {
		return nil, err
	}
	return out.stdout, nil
}

func isHEIC(typ string) bool { return typ == "image/heic" || typ == "image/heif" }
