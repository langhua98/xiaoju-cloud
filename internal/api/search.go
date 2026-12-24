package api

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/meta"
)

// searchItem 是搜索结果里的一个条目：和目录列表的条目一样（带缩略图），另外带上从根目录算起的路径。
type searchItem struct {
	listItem
	Path string         `json:"path"`
	Tags []meta.FileTag `json:"tags,omitempty"` // 自动标签（类型、拍摄地、设备、来源），网页上写着为什么搜到
}

// GET /api/search?q=名字里的字&private=1&cursor=&limit=
// 网页、App 的全盘搜索：在整个网盘（不含回收站）里找文件和文件夹，不分大小写。搜索词按空格分开，
// 每个词都要出现在名字、自动标签（“京都”“截图”“iPhone 15 Pro”）或拍摄年月（“2025年10月”）里。
// 带 folder=文件夹 id 时只在那个文件夹里（任意层）找，路径也从它算起。
// 私密文件夹连同里面的默认不搜，网页解锁私密相册以后带 private=1 才搜。
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	if len([]rune(q)) > 200 {
		writeError(w, http.StatusBadRequest, "q is too long")
		return
	}
	tq := meta.TreeQuery{Name: q, AllowPrivate: r.URL.Query().Get("private") == "1", TimeZone: s.loc.String()}
	if v := r.URL.Query().Get("folder"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid folder id")
			return
		}
		tq.Root = &id
	}
	tq.Limit, tq.Offset = page(r)
	found, err := s.svc.Store().SearchTree(r.Context(), s.userID, tq)
	if err != nil {
		s.fail(w, err)
		return
	}
	files := make([]*meta.File, len(found))
	for i, it := range found {
		files[i] = it.File
	}
	items, err := s.withThumbs(r.Context(), files)
	if err != nil {
		s.fail(w, err)
		return
	}
	ids := make([]uuid.UUID, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	tagsOf, err := s.svc.Store().TagsOf(r.Context(), ids)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]searchItem, len(items))
	for i := range items {
		out[i] = searchItem{listItem: items[i], Path: found[i].Path, Tags: tagsOf[files[i].ID]}
	}
	writeJSONGzip(w, r, http.StatusOK, map[string]any{"items": out, "next_cursor": nextCursor(tq.Offset, tq.Limit, len(out))})
}
