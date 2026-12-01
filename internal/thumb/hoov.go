package thumb

import (
	"encoding/binary"
	"io"
)

// iPhone 有些视频（比如从“照片”里剪辑、导出的）开头有一个 hoov 盒子：写文件时先占位的旧索引，
// 真正的索引（moov）在文件末尾。ffmpeg 看到 hoov 会当成 moov 用（日志里是
// “Detected moov in a free or hoov atom”），里面的偏移对不上，就截不出画面，报 Invalid data。
// 这里在交给 ffmpeg 之前把顶层的 hoov 盒子当成 free（空闲区，跳过）给它看，存储里的文件不改。

// maxTopBoxes 最多看多少个顶层盒子（正常的 MOV 只有四五个）。
const maxTopBoxes = 64

// findHoov 返回顶层 hoov 盒子类型字段（4 字节）在文件中的偏移。
// 只有后面确实还有真正的 moov 时才返回，否则返回 nil（不动它，让 ffmpeg 照原样处理）。
// 读完会把 rs 移回开头。
func findHoov(rs io.ReadSeeker) ([]int64, error) {
	size, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	var hoov []int64
	moov := false
	var off int64
	for i := 0; i < maxTopBoxes && off+8 <= size; i++ {
		var hdr [16]byte
		if _, err := rs.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
		n, err := io.ReadFull(rs, hdr[:min(int64(len(hdr)), size-off)])
		if err != nil && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		if n < 8 {
			break
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 0: // 一直到文件末尾
			boxSize = size - off
		case 1: // 64 位长度
			if n < 16 {
				return nil, nil
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
		}
		if boxSize < 8 || off+boxSize > size {
			break // 结构不对，交给 ffmpeg 自己判断
		}
		switch typ {
		case "hoov":
			hoov = append(hoov, off+4)
		case "moov":
			moov = true
		}
		off += boxSize
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if !moov {
		return nil, nil
	}
	return hoov, nil
}

// hoovAsFree 读出来的内容和原文件一样，只是 at 里每个偏移处的 4 个字节换成 "free"。
type hoovAsFree struct {
	io.ReadSeeker
	at  []int64
	pos int64
}

func (r *hoovAsFree) Read(p []byte) (int, error) {
	n, err := r.ReadSeeker.Read(p)
	start, end := r.pos, r.pos+int64(n)
	for _, at := range r.at {
		for i := int64(0); i < 4; i++ {
			if o := at + i; o >= start && o < end {
				p[o-start] = "free"[i]
			}
		}
	}
	r.pos = end
	return n, err
}

func (r *hoovAsFree) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.ReadSeeker.Seek(offset, whence)
	if err == nil {
		r.pos = pos
	}
	return pos, err
}
