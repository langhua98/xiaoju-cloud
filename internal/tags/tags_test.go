package tags

import (
	"reflect"
	"testing"

	"github.com/langhua98/xiaoju-cloud/internal/thumb"
)

func names(ts []Tag) []string {
	out := []string{}
	for _, t := range ts {
		out = append(out, t.Kind+":"+t.Name)
	}
	return out
}

func TestFor(t *testing.T) {
	cases := []struct {
		name, mime string
		m          *thumb.Meta
		want       []string
	}{
		{"IMG_1234.HEIC", "image/heic", &thumb.Meta{HasGPS: true, Lat: 35.0116, Lon: 135.7681, Make: "Apple", Model: "iPhone 15 Pro",
			Lens: "iPhone 15 Pro front TrueDepth camera 2.69mm f/1.9"},
			[]string{"type:照片", "place:日本", "place:京都府", "place:京都", "device:iPhone 15 Pro", "device:自拍"}},
		{"IMG_0001.PNG", "image/png", &thumb.Meta{Screenshot: true}, []string{"type:截图"}},
		{"Screenshot_20250101.jpg", "image/jpeg", nil, []string{"type:截图"}},
		{"DSC00012.JPG", "image/jpeg", &thumb.Meta{Make: "SONY", Model: "ILCE-7M3"}, []string{"type:照片", "device:ILCE-7M3", "device:SONY"}},
		{"mmexport1700000000000.jpg", "image/jpeg", nil, []string{"type:照片", "source:微信"}},
		{"RPReplay_Final1700000000.MP4", "video/mp4", nil, []string{"type:视频", "type:录屏"}},
		{"IMG_5678.MOV", "video/quicktime", &thumb.Meta{HasGPS: true, Lat: 39.9042, Lon: 116.4074, Model: "iPhone 13"},
			[]string{"type:视频", "place:中国", "place:北京", "device:iPhone 13"}},
		{"发票.pdf", "application/pdf", nil, []string{"type:PDF", "type:文档"}},
		{"预算.XLSX", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", nil, []string{"type:表格"}},
		{"notes.bin", "application/octet-stream", nil, []string{}},
		{"ocean.jpg", "image/jpeg", &thumb.Meta{HasGPS: true, Lat: 0, Lon: -140}, []string{"type:照片"}},
	}
	for _, c := range cases {
		if got := names(For(c.name, c.mime, c.m)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("For(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAlias(t *testing.T) {
	if Alias(" Photo ") != "照片" || Alias("京都") != "" {
		t.Fatal("alias lookup wrong")
	}
}
