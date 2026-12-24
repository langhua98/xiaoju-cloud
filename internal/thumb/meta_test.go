package thumb

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"testing"
	"time"
)

// testdata/gps.jpg：Pillow 写的 EXIF，iPhone 15 Pro 前置镜头，2025-10-18 14:30 +09:00，京都（35°0'41.76"N 135°46'5.16"E）。
func TestPhotoMeta(t *testing.T) {
	b, err := os.ReadFile("testdata/gps.jpg")
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, m Meta) {
		t.Helper()
		want := time.Date(2025, 10, 18, 14, 30, 0, 0, time.FixedZone("", 9*3600))
		if !m.Taken.Equal(want) || m.Make != "Apple" || m.Model != "iPhone 15 Pro" || m.Lens != "iPhone 15 Pro front TrueDepth camera 2.69mm f/1.9" || m.Screenshot {
			t.Errorf("meta = %+v", m)
		}
		if !m.HasGPS || math.Abs(m.Lat-35.0116) > 1e-4 || math.Abs(m.Lon-135.7681) > 1e-4 {
			t.Errorf("gps = %v %v %v", m.HasGPS, m.Lat, m.Lon)
		}
	}
	check(t, photoMeta(bytes.NewReader(b), int64(len(b)), "image/jpeg", nil))

	// Generator.Meta 只用 ReadSeeker 读（不需要 vips、ffmpeg）
	g := &Generator{}
	m, err := g.Meta(context.Background(), func(context.Context) (io.ReadSeekCloser, error) {
		return nopCloser{bytes.NewReader(b)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(t, *m)

	// 没有 EXIF 的、坏掉的：什么都没有，不报错
	if m := photoMeta(bytes.NewReader(b[:200]), 200, "image/jpeg", nil); m.HasGPS || m.Model != "" {
		t.Errorf("truncated: %+v", m)
	}
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func TestVideoMeta(t *testing.T) {
	stderr := `  Metadata:
    major_brand     : qt
    creation_time   : 2025-10-18T05:30:00.000000Z
    com.apple.quicktime.location.ISO6709: +35.0116+135.7681+045.000/
    com.apple.quicktime.make: Apple
    com.apple.quicktime.model: iPhone 15 Pro
    com.apple.quicktime.creationdate: 2025-10-18T14:30:00+0900
`
	m := videoMeta(stderr)
	if !m.HasGPS || m.Lat != 35.0116 || m.Lon != 135.7681 || m.Make != "Apple" || m.Model != "iPhone 15 Pro" || m.Taken.IsZero() {
		t.Errorf("videoMeta = %+v", m)
	}
	// 安卓手机写的 location
	if m := videoMeta("    location        : -33.8688+151.2093/\n"); !m.HasGPS || m.Lat != -33.8688 || m.Lon != 151.2093 {
		t.Errorf("android location = %+v", m)
	}
	if m := videoMeta("    location        : +00.0000+000.0000/\n"); m.HasGPS {
		t.Errorf("0,0 should be ignored: %+v", m)
	}
}
