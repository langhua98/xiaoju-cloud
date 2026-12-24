package meta

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FileTag 是文件的一个标签（见 internal/tags）。
type FileTag struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Geo 是拍摄坐标（度；南纬、西经为负）。
type Geo struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// SetTags 换掉一个文件的标签和拍摄坐标（没有时传 nil），并记下是哪一版规则打的。文件在这期间被永久删除时什么也不做。
func (s *Store) SetTags(ctx context.Context, fileID uuid.UUID, tags []FileTag, geo *Geo, version int) error {
	var lat, lon *float64
	if geo != nil {
		lat, lon = &geo.Lat, &geo.Lon
	}
	names := make([]string, len(tags))
	kinds := make([]string, len(tags))
	for i, t := range tags {
		names[i], kinds[i] = t.Name, t.Kind
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE files SET tags_version = $2, lat = $3, lon = $4 WHERE id = $1`, fileID, version, lat, lon)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM file_tags WHERE file_id = $1`, fileID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO file_tags (file_id, tag, kind, pos)
			SELECT $1, t.name, t.kind, t.pos FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS t(name, kind, pos)
			ON CONFLICT DO NOTHING`, fileID, names, kinds)
		return err
	})
}

// TagsOf 返回这些文件的标签（按打标签时的先后：类型、拍摄地、设备、来源）。
func (s *Store) TagsOf(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]FileTag, error) {
	out := make(map[uuid.UUID][]FileTag)
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT file_id, tag, kind FROM file_tags WHERE file_id = ANY($1)
		ORDER BY file_id, pos`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var t FileTag
		if err := rows.Scan(&id, &t.Name, &t.Kind); err != nil {
			return nil, err
		}
		out[id] = append(out[id], t)
	}
	return out, rows.Err()
}

// ListTagBackfill 按上传先后列出还没打标签、或者是旧规则打的文件，从 (afterCreated, afterID) 之后开始，最多 limit 个。
func (s *Store) ListTagBackfill(ctx context.Context, version int, afterCreated time.Time, afterID uuid.UUID, limit int) ([]*File, error) {
	rows, err := s.db.Query(ctx, `
		SELECT `+fileColumns+` FROM files
		WHERE type = 'file' AND status = 'active' AND trashed_at IS NULL AND tags_version < $1
		  AND (created_at, id) > ($2, $3)
		ORDER BY created_at, id
		LIMIT $4`, version, afterCreated, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
