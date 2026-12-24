package meta

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// App 的「自动整理」、地图、按标签看：都在整个网盘里找，不含回收站和私密文件夹（连同里面的）。

// TagCount 是一个标签和它下面有几个文件。Cover 是最新的一张照片 / 视频（没有时为 nil）。
type TagCount struct {
	FileTag
	Count int64
	Cover *uuid.UUID
}

// TagCounts 列出所有标签和数量，多的在前。地点只列城市那一级（离城市远的照片是省或国家），免得京都、京都府、日本各来一份。
func (s *Store) TagCounts(ctx context.Context, userID uuid.UUID) ([]TagCount, error) {
	rows, err := s.db.Query(ctx, treeCTE+`, live AS (
			SELECT f.id, f.mime, f.name, COALESCE(f.taken_at, f.created_at) AS at
			FROM tree t JOIN files f ON f.id = t.id WHERE f.type = 'file'
		), leaf AS (
			SELECT DISTINCT tag FROM (
				SELECT DISTINCT ON (g.file_id) g.tag FROM file_tags g JOIN live l ON l.id = g.file_id
				WHERE g.kind = 'place' ORDER BY g.file_id, g.pos DESC
			) x
		)
		SELECT g.tag, g.kind, count(*),
		       (array_agg(l.id ORDER BY l.at DESC, l.id) FILTER (WHERE `+isPhotoSQL+` OR `+isVideoSQL+`))[1]
		FROM file_tags g JOIN live l ON l.id = g.file_id
		WHERE g.kind <> 'place' OR g.tag IN (SELECT tag FROM leaf)
		GROUP BY g.tag, g.kind ORDER BY count(*) DESC, g.tag`, userID, nil, false)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagCount{}
	for rows.Next() {
		var t TagCount
		if err := rows.Scan(&t.Name, &t.Kind, &t.Count, &t.Cover); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// LibraryQuery 是「按标签看」「地图上点开一叠」的条件，几个条件要同时满足。
type LibraryQuery struct {
	Tag      string // 有这个标签的（一字不差），照片、视频以外的文件也算；为空时只要照片、视频
	NoGeo    bool   // 没有拍摄坐标的
	From, To *time.Time
	CellSize float64 // 地图格子的边长（度），和 CellX、CellY 一起用：只要落在这些格子里的
	CellX    []int64
	CellY    []int64
	Limit    int
	Offset   int
}

// Library 按条件列文件，拍摄时间新的在前，同时返回一共有几个。
func (s *Store) Library(ctx context.Context, userID uuid.UUID, q LibraryQuery) (files []*File, total int, err error) {
	if q.CellX == nil {
		q.CellX, q.CellY = []int64{}, []int64{}
	}
	if q.CellSize <= 0 {
		q.CellSize = 1
	}
	const where = `
		FROM tree t JOIN files f ON f.id = t.id
		WHERE f.type = 'file'
		  AND CASE WHEN $4 = '' THEN ` + isPhotoSQL + ` OR ` + isVideoSQL + `
		           ELSE EXISTS (SELECT 1 FROM file_tags g WHERE g.file_id = f.id AND g.tag = $4) END
		  AND (NOT $5 OR f.lat IS NULL)
		  AND ($6::timestamptz IS NULL OR COALESCE(f.taken_at, f.created_at) >= $6)
		  AND ($7::timestamptz IS NULL OR COALESCE(f.taken_at, f.created_at) < $7)
		  AND (cardinality($9::bigint[]) = 0 OR (floor(f.lon / $8::float8)::bigint, floor(f.lat / $8::float8)::bigint)
		       IN (SELECT * FROM unnest($9::bigint[], $10::bigint[])))`
	args := []any{userID, nil, false, q.Tag, q.NoGeo, q.From, q.To, q.CellSize, q.CellX, q.CellY}
	if err := s.db.QueryRow(ctx, treeCTE+` SELECT count(*)`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(ctx, treeCTE+` SELECT `+prefixed("f", fileColumns)+where+`
		ORDER BY COALESCE(f.taken_at, f.created_at) DESC, f.id LIMIT $11 OFFSET $12`, append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, 0, err
		}
		files = append(files, f)
	}
	return files, total, rows.Err()
}

// GeoPoint 是地图上的一张照片（或视频）。Place 是最细的那一级地名，附近没有认得的地方时为空。
type GeoPoint struct {
	ID    uuid.UUID
	Lat   float64
	Lon   float64
	Place string
}

// GeoPoints 列出有拍摄坐标的照片、视频，新的在前。
func (s *Store) GeoPoints(ctx context.Context, userID uuid.UUID, from, to *time.Time) ([]GeoPoint, error) {
	rows, err := s.db.Query(ctx, treeCTE+`
		SELECT f.id, f.lat, f.lon, COALESCE((
		       SELECT g.tag FROM file_tags g WHERE g.file_id = f.id AND g.kind = 'place' ORDER BY g.pos DESC LIMIT 1), '')
		FROM tree t JOIN files f ON f.id = t.id
		WHERE f.type = 'file' AND f.lat IS NOT NULL AND f.lon IS NOT NULL
		  AND ($4::timestamptz IS NULL OR COALESCE(f.taken_at, f.created_at) >= $4)
		  AND ($5::timestamptz IS NULL OR COALESCE(f.taken_at, f.created_at) < $5)
		ORDER BY COALESCE(f.taken_at, f.created_at) DESC, f.id`, userID, nil, false, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GeoPoint
	for rows.Next() {
		var p GeoPoint
		if err := rows.Scan(&p.ID, &p.Lat, &p.Lon, &p.Place); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FolderPath 返回文件所在的文件夹从根目录算起的路径（“旅行/京都”），在最上层时为空。
func (s *Store) FolderPath(ctx context.Context, userID, fileID uuid.UUID) (string, error) {
	var path string
	err := s.db.QueryRow(ctx, `
		WITH RECURSIVE up AS (
			SELECT p.id, p.parent_id, p.name, 1 AS depth FROM files f JOIN files p ON p.id = f.parent_id
			WHERE f.id = $2 AND f.user_id = $1
			UNION ALL
			SELECT p.id, p.parent_id, p.name, up.depth + 1 FROM files p JOIN up ON p.id = up.parent_id WHERE up.depth < 64
		)
		SELECT COALESCE(string_agg(name, '/' ORDER BY depth DESC), '') FROM up`, userID, fileID).Scan(&path)
	return path, err
}
