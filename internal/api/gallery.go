package api

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/meta"
)

// sortChildren 按 ?sort= 重排目录内容：name、size（大的在前）、type（扩展名）；其他值不动（拍摄 / 上传时间，新的在前）。
// 文件夹总在最前面。
func sortChildren(items []*meta.File, by string) {
	var less func(a, b *meta.File) int
	name := func(a, b *meta.File) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) }
	switch by {
	case "name":
		less = name
	case "size":
		less = func(a, b *meta.File) int { return cmp.Compare(b.Size, a.Size) }
	case "type":
		less = func(a, b *meta.File) int {
			return cmp.Or(cmp.Compare(strings.ToLower(path.Ext(a.Name)), strings.ToLower(path.Ext(b.Name))), name(a, b))
		}
	default:
		return
	}
	slices.SortStableFunc(items, func(a, b *meta.File) int {
		if a.Type != b.Type {
			if a.Type == meta.TypeFolder {
				return -1
			}
			return 1
		}
		if a.Type == meta.TypeFolder {
			return name(a, b)
		}
		return less(a, b)
	})
}

type timelineMonth struct {
	Year   int    `json:"year"`
	Month  int    `json:"month"`
	Offset int    `json:"offset"` // 这个月的第一张在 /children 列表里是第几个（从 0 算）
	Count  int    `json:"count"`  // 照片、视频的数量
	Cover  string `json:"cover,omitempty"`
}

// GET /api/folders/{id}/timeline：文件夹里的照片、视频每个月有几张，从 /children 的第几个开始。
// App 的「年 / 月」和右边的时间轴用：不用把前面的都取下来就能跳到某个月。
func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	items, err := s.svc.Store().ListChildren(r.Context(), s.userID, &id)
	if err != nil {
		s.fail(w, err)
		return
	}
	months := []timelineMonth{}
	photos, videos := 0, 0
	for i, f := range items {
		video := isVideoFile(f)
		if f.Type != meta.TypeFile || !(video || isPhotoFile(f)) {
			continue
		}
		if video {
			videos++
		} else {
			photos++
		}
		at := f.CreatedAt
		if f.TakenAt != nil {
			at = *f.TakenAt
		}
		at = at.In(s.loc)
		if n := len(months); n == 0 || months[n-1].Year != at.Year() || months[n-1].Month != int(at.Month()) {
			months = append(months, timelineMonth{Year: at.Year(), Month: int(at.Month()), Offset: i, Cover: s.thumbURL(f.ID)})
		}
		months[len(months)-1].Count++
	}
	writeJSONGzip(w, r, http.StatusOK, map[string]any{"months": months, "photos": photos, "videos": videos})
}

func hasExt(f *meta.File, exts ...string) bool {
	return slices.Contains(exts, strings.ToLower(path.Ext(f.Name)))
}

// 和 meta 里的 isPhotoSQL、isVideoSQL 一样的规则（先看是不是照片）
func isPhotoFile(f *meta.File) bool {
	return strings.HasPrefix(f.Mime, "image/") ||
		hasExt(f, ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".heif", ".bmp", ".avif", ".tif", ".tiff", ".dng", ".raw")
}

func isVideoFile(f *meta.File) bool {
	return !isPhotoFile(f) && (strings.HasPrefix(f.Mime, "video/") ||
		hasExt(f, ".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".3gp", ".wmv", ".flv", ".mts"))
}

// withPlaces 给照片、视频附上拍摄地。
func (s *Server) withPlaces(ctx context.Context, items []listItem) error {
	var ids []uuid.UUID
	for _, it := range items {
		if it.Type == meta.TypeFile {
			ids = append(ids, it.ID)
		}
	}
	tags, err := s.svc.Store().TagsOf(ctx, ids)
	if err != nil {
		return err
	}
	for i := range items {
		for _, t := range tags[items[i].ID] {
			if t.Kind == "place" {
				items[i].Place = t.Name // 国家、省、城市依次排，留最后一个
			}
		}
	}
	return nil
}

type tagItem struct {
	meta.FileTag
	Count int64  `json:"count"`
	Cover string `json:"cover,omitempty"`
}

// GET /api/tags：所有自动标签和数量（不含私密文件夹里的），多的在前。
func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.svc.Store().TagCounts(r.Context(), s.userID)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]tagItem, len(tags))
	for i, t := range tags {
		out[i] = tagItem{FileTag: t.FileTag, Count: t.Count}
		if t.Cover != nil {
			out[i].Cover = s.thumbURL(*t.Cover)
		}
	}
	writeJSONGzip(w, r, http.StatusOK, map[string]any{"items": out})
}

// yearRange 把 ?year=2025 换成起止时间；没带时都是 nil。
func (s *Server) yearRange(w http.ResponseWriter, r *http.Request) (from, to *time.Time, ok bool) {
	v := r.URL.Query().Get("year")
	if v == "" {
		return nil, nil, true
	}
	y, err := strconv.Atoi(v)
	if err != nil || y < 1 || y > 9998 {
		writeError(w, http.StatusBadRequest, "invalid year")
		return nil, nil, false
	}
	a, b := time.Date(y, 1, 1, 0, 0, 0, 0, s.loc), time.Date(y+1, 1, 1, 0, 0, 0, 0, s.loc)
	return &a, &b, true
}

// GET /api/library?tag=京都&year=2025&nogeo=1&cell=&cells=&limit=&offset=
// 整个网盘里（不含私密文件夹）符合条件的文件，拍摄时间新的在前，分批取的方式和 /children 一样。
// cell、cells 是 /api/map 给的：地图上点开一叠照片时原样带回来。
func (s *Server) library(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q := meta.LibraryQuery{Tag: strings.TrimSpace(v.Get("tag")), NoGeo: v.Get("nogeo") == "1"}
	var ok bool
	if q.From, q.To, ok = s.yearRange(w, r); !ok {
		return
	}
	if c := v.Get("cells"); c != "" {
		size, err := strconv.ParseFloat(v.Get("cell"), 64)
		parts := strings.Split(c, ",")
		if err != nil || !(size >= minMapCell/4 && size <= maxMapCell) || len(parts) > 500 {
			writeError(w, http.StatusBadRequest, "invalid cells")
			return
		}
		q.CellSize = size
		for _, p := range parts {
			a, b, _ := strings.Cut(p, "_")
			x, e1 := strconv.ParseInt(a, 10, 64)
			y, e2 := strconv.ParseInt(b, 10, 64)
			if e1 != nil || e2 != nil {
				writeError(w, http.StatusBadRequest, "invalid cells")
				return
			}
			q.CellX, q.CellY = append(q.CellX, x), append(q.CellY, y)
		}
	}
	q.Limit, _ = strconv.Atoi(v.Get("limit"))
	if q.Limit <= 0 || q.Limit > 1000 {
		q.Limit = 200
	}
	q.Offset, _ = strconv.Atoi(v.Get("offset"))
	q.Offset = max(0, q.Offset)
	files, total, err := s.svc.Store().Library(r.Context(), s.userID, q)
	if err != nil {
		s.fail(w, err)
		return
	}
	items, err := s.withThumbs(r.Context(), files)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.withPlaces(r.Context(), items); err != nil {
		s.fail(w, err)
		return
	}
	resp := map[string]any{"items": items, "total": total}
	if end := q.Offset + len(items); len(items) > 0 && end < total {
		resp["next"] = end
	}
	writeJSONGzip(w, r, http.StatusOK, resp)
}

const (
	minMapCell = 1.0 / 16384 // 约 7 米
	maxMapCell = 64.0
)

type mapCluster struct {
	Lat    float64 `json:"lat"`
	Lon    float64 `json:"lon"`
	Count  int     `json:"count"`
	Name   string  `json:"name"`   // 照片最多的地名，不认得时为空
	Places int     `json:"places"` // 里面有几个不同的地名
	Cover  string  `json:"cover"`  // 最新一张的缩略图
	Cells  string  `json:"cells"`  // 里面的小格子 "x_y,x_y"，点开时原样传给 /api/library
}

// GET /api/map?cell=0.5&year=2025&south=&west=&north=&east=
// 地图上的照片，挨得近的聚成一叠。cell 是两叠之间大约隔几度（App 按缩放级别算），取成 2 的整数次幂，
// 这样拖动地图时每一叠不会变来变去。先在全部照片上聚，再只返回看得见的范围里的。
func (s *Server) photoMap(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	cell, err := strconv.ParseFloat(v.Get("cell"), 64)
	if err != nil || !(cell > 0) || math.IsInf(cell, 0) {
		writeError(w, http.StatusBadRequest, "invalid cell")
		return
	}
	cell = math.Exp2(math.Round(math.Log2(min(max(cell, minMapCell), maxMapCell))))
	from, to, ok := s.yearRange(w, r)
	if !ok {
		return
	}
	bounds := [4]float64{-90, -180, 90, 180}
	for i, k := range []string{"south", "west", "north", "east"} {
		if x := v.Get(k); x != "" {
			if bounds[i], err = strconv.ParseFloat(x, 64); err != nil {
				writeError(w, http.StatusBadRequest, "invalid "+k)
				return
			}
		}
	}
	all, err := s.svc.Store().GeoPoints(r.Context(), s.userID)
	if err != nil {
		s.fail(w, err)
		return
	}
	// years 是所有照片去过的年份（不管现在筛的哪年），App 用来排年份按钮
	years, points := []int{}, make([]meta.GeoPoint, 0, len(all))
	for _, p := range all {
		if y := p.At.In(s.loc).Year(); len(years) == 0 || years[len(years)-1] != y {
			years = append(years, y)
		}
		if from == nil || (!p.At.Before(*from) && p.At.Before(*to)) {
			points = append(points, p)
		}
	}
	_, noGeo, err := s.svc.Store().Library(r.Context(), s.userID, meta.LibraryQuery{NoGeo: true, From: from, To: to, Limit: 0})
	if err != nil {
		s.fail(w, err)
		return
	}
	places := map[string]bool{}
	for _, p := range points {
		if p.Place != "" {
			places[p.Place] = true
		}
	}
	out := []mapCluster{}
	for _, c := range clusterPoints(points, cell) {
		// 跨过 180° 经线时 west > east
		in := c.Lon >= bounds[1] && c.Lon <= bounds[3]
		if bounds[1] > bounds[3] {
			in = c.Lon >= bounds[1] || c.Lon <= bounds[3]
		}
		if !in || c.Lat < bounds[0] || c.Lat > bounds[2] {
			continue
		}
		c.Cover = s.thumbURL(c.cover)
		out = append(out, c.mapCluster)
		if len(out) == 300 {
			break
		}
	}
	writeJSONGzip(w, r, http.StatusOK, map[string]any{
		"clusters": out, "cell": cell / 4, "located": len(points), "unlocated": noGeo, "places": len(places), "years": years,
	})
}

type cluster struct {
	mapCluster
	cover uuid.UUID
}

// clusterPoints 把照片聚成一叠一叠，多的在前。先分进边长 cell/4 的小格子，再从照片最多的格子开始，把 cell 以内还没归类的
// 格子并进来：一座城市不会因为正好压在格子线上被切成两叠。points 要按新的在前排好（封面取第一张）。
func clusterPoints(points []meta.GeoPoint, cell float64) []cluster {
	type key struct{ x, y int64 }
	fine := cell / 4
	groups := map[key][]int{}
	for i, p := range points {
		k := key{int64(math.Floor(p.Lon / fine)), int64(math.Floor(p.Lat / fine))}
		groups[k] = append(groups[k], i)
	}
	order := make([]key, 0, len(groups))
	for k := range groups {
		order = append(order, k)
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		return cmp.Or(cmp.Compare(len(groups[b]), len(groups[a])), cmp.Compare(a.x, b.x), cmp.Compare(a.y, b.y)) < 0
	})
	var out []cluster
	for _, seed := range order {
		if groups[seed] == nil {
			continue
		}
		var c cluster
		var cells []string
		names := map[string]int{}
		first := len(points)
		for dx := int64(-4); dx <= 4; dx++ {
			for dy := int64(-4); dy <= 4; dy++ {
				k := key{seed.x + dx, seed.y + dy}
				if dx*dx+dy*dy > 16 || groups[k] == nil {
					continue
				}
				for _, i := range groups[k] {
					p := points[i]
					c.Lat += p.Lat
					c.Lon += p.Lon
					c.Count++
					if p.Place != "" {
						names[p.Place]++
					}
					first = min(first, i)
				}
				cells = append(cells, strconv.FormatInt(k.x, 10)+"_"+strconv.FormatInt(k.y, 10))
				delete(groups, k)
			}
		}
		c.Lat /= float64(c.Count)
		c.Lon /= float64(c.Count)
		c.cover = points[first].ID
		c.Cells = strings.Join(cells, ",")
		c.Places = len(names)
		for n, k := range names {
			if k > names[c.Name] || (k == names[c.Name] && n < c.Name) {
				c.Name = n
			}
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

// GET /api/files/{id}/info：看大图时的信息卡：自动标签、在哪个文件夹。
func (s *Server) fileInfo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	f, err := s.svc.Store().Get(r.Context(), s.userID, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	tags, err := s.svc.Store().TagsOf(r.Context(), []uuid.UUID{f.ID})
	if err != nil {
		s.fail(w, err)
		return
	}
	folder, err := s.svc.Store().FolderPath(r.Context(), s.userID, f.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	list := tags[f.ID]
	if list == nil {
		list = []meta.FileTag{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": list, "folder": folder})
}
