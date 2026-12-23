// Package tags 按文件自带的信息给文件打标签：类型、拍摄地、设备、来源。
//
// 只看文件名、文件类型和照片 / 视频的元数据（EXIF、QuickTime），不识别图片内容，什么也不发到外面。
// 拍摄时间不存成标签：搜索时直接按 files.taken_at 比（手机备份会在之后补上拍摄时间，存成标签会过时）。
package tags

import (
	"path"
	"regexp"
	"strings"

	"github.com/langhua98/xiaoju-cloud/internal/places"
	"github.com/langhua98/xiaoju-cloud/internal/thumb"
)

// Version 是现在的打标签规则的版本。改了规则就加一，老文件会在后台重打（BackfillTags）。
const Version = 1

// 标签的种类
const (
	KindType   = "type"
	KindPlace  = "place"
	KindDevice = "device"
	KindSource = "source"
)

type Tag struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

var (
	screenshotRe = regexp.MustCompile(`(?i)screenshot|screen shot|截屏|截图|屏幕快照|snipaste`)
	recordingRe  = regexp.MustCompile(`(?i)rpreplay|screenrecord|screen recording|屏幕录制|录屏`)
	wechatRe     = regexp.MustCompile(`(?i)^(mmexport|wx_camera|microMsg)|微信`)

	byExt = map[string][]string{
		".pdf": {"PDF", "文档"},
		".doc": {"文档"}, ".docx": {"文档"}, ".odt": {"文档"}, ".pages": {"文档"}, ".rtf": {"文档"},
		".txt": {"文档"}, ".md": {"文档"}, ".epub": {"电子书"}, ".mobi": {"电子书"},
		".xls": {"表格"}, ".xlsx": {"表格"}, ".csv": {"表格"}, ".numbers": {"表格"}, ".ods": {"表格"},
		".ppt": {"演示文稿"}, ".pptx": {"演示文稿"}, ".key": {"演示文稿"}, ".odp": {"演示文稿"},
		".zip": {"压缩包"}, ".rar": {"压缩包"}, ".7z": {"压缩包"}, ".tar": {"压缩包"}, ".gz": {"压缩包"},
		".apk": {"安装包"}, ".ipa": {"安装包"}, ".exe": {"安装包"}, ".dmg": {"安装包"}, ".msi": {"安装包"},
	}
)

// For 给一个文件打标签。m 是照片 / 视频里读出来的元数据，没有（不是照片视频、读不出来）时传 nil。
func For(name, mime string, m *thumb.Meta) []Tag {
	var out []Tag
	seen := map[string]bool{}
	add := func(kind string, names ...string) {
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" || seen[strings.ToLower(n)] {
				continue
			}
			seen[strings.ToLower(n)] = true
			out = append(out, Tag{n, kind})
		}
	}
	if m == nil {
		m = &thumb.Meta{}
	}

	ext := strings.ToLower(path.Ext(name))
	switch {
	case strings.HasPrefix(mime, "image/"):
		if m.Screenshot || screenshotRe.MatchString(name) {
			add(KindType, "截图")
		} else {
			add(KindType, "照片")
		}
	case strings.HasPrefix(mime, "video/"):
		add(KindType, "视频")
		if recordingRe.MatchString(name) {
			add(KindType, "录屏")
		}
	case strings.HasPrefix(mime, "audio/"):
		add(KindType, "音频")
	default:
		add(KindType, byExt[ext]...)
	}

	if m.HasGPS {
		if p, ok := places.Lookup(m.Lat, m.Lon); ok {
			add(KindPlace, p.Country, p.Region, p.City)
		}
	}

	if m.Model != "" {
		add(KindDevice, m.Model)
		// 型号里没带厂商名的（SONY 的 ILCE-7M3）把厂商也加上
		if m.Make != "" && !strings.Contains(strings.ToLower(m.Model), strings.ToLower(m.Make)) && !isApple(m.Make) {
			add(KindDevice, m.Make)
		}
	}
	if strings.Contains(strings.ToLower(m.Lens), "front") {
		add(KindDevice, "自拍")
	}

	if wechatRe.MatchString(name) {
		add(KindSource, "微信")
	}
	return out
}

func isApple(make string) bool { return strings.EqualFold(make, "Apple") }

// aliases：搜索时英文、常见说法也能找到中文标签（搜 photo 找到“照片”）。
var aliases = map[string]string{
	"photo": "照片", "photos": "照片", "picture": "照片", "image": "照片", "图片": "照片", "相片": "照片",
	"video": "视频", "videos": "视频", "movie": "视频", "影片": "视频",
	"screenshot": "截图", "截屏": "截图", "screen recording": "录屏", "录屏幕": "录屏",
	"selfie": "自拍", "audio": "音频", "录音": "音频", "music": "音频",
	"document": "文档", "doc": "文档", "spreadsheet": "表格", "excel": "表格",
	"ppt": "演示文稿", "slides": "演示文稿", "幻灯片": "演示文稿",
	"zip": "压缩包", "wechat": "微信", "weixin": "微信",
}

// Alias 返回搜索词对应的标签名（没有时返回空）。
func Alias(term string) string {
	return aliases[strings.ToLower(strings.TrimSpace(term))]
}
