package meta

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 永久删除的文件不删存储端的分块，记录（含包裹后的文件密钥）和分块位置挪进 purged_files，
// 目录里看不到，需要时恢复（RestorePurged）。见 migrations/0020_purged_files.up.sql。

// PurgedFile 是一个永久删除了、还能恢复的文件。
type PurgedFile struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	Path     string    `json:"path"` // 删除时所在的文件夹
	Size     int64     `json:"size"`
	Mime     string    `json:"mime"`
	PurgedAt time.Time `json:"purged_at"`
}

// ArchiveFile 把一个文件的记录和分块位置挪进 purged_files，再从目录里删掉（分块记录、缩略图跟着级联删除）。
func (s *Store) ArchiveFile(ctx context.Context, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		WITH RECURSIVE up AS (
			SELECT parent_id, 0 AS depth, ''::text AS name FROM files WHERE id = $1
			UNION ALL
			SELECT f.parent_id, up.depth + 1, f.name FROM files f JOIN up ON f.id = up.parent_id WHERE up.depth < 64
		)
		INSERT INTO purged_files (id, user_id, name, path, size, mime, file, parts)
		SELECT f.id, f.user_id, f.name,
		       '/' || COALESCE((SELECT string_agg(name, '/' ORDER BY depth DESC) FROM up WHERE depth > 0), ''),
		       f.size, f.mime, to_jsonb(f),
		       COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.part_no) FROM file_parts p WHERE p.file_id = f.id), '[]')
		FROM files f WHERE f.id = $1 AND f.type = 'file'
		ON CONFLICT (id) DO UPDATE SET file = EXCLUDED.file, parts = EXCLUDED.parts, purged_at = now()`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM files WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListPurged 列出永久删除了的文件，最近删的在前。
func (s *Store) ListPurged(ctx context.Context, userID uuid.UUID, limit, offset int) ([]PurgedFile, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, name, path, size, mime, purged_at FROM purged_files
		WHERE user_id = $1 ORDER BY purged_at DESC, name LIMIT $2 OFFSET $3`, userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PurgedFile{}
	for rows.Next() {
		var p PurgedFile
		if err := rows.Scan(&p.ID, &p.Name, &p.Path, &p.Size, &p.Mime, &p.PurgedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RestorePurged 把永久删除的文件放回目录：原来的文件夹还在就放回去，不在了放根目录；
// 重名时文件名后面加「(恢复)」。分块记录一起放回去，文件照常能读。
func (s *Store) RestorePurged(ctx context.Context, userID, id uuid.UUID) (*File, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var name string
	var parent *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT name, NULLIF(file->>'parent_id', '')::uuid FROM purged_files WHERE id = $1 AND user_id = $2 FOR UPDATE`,
		id, userID).Scan(&name, &parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if parent != nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE id = $1 AND user_id = $2 AND type = 'folder'
			AND status = 'active' AND trashed_at IS NULL)`, *parent, userID).Scan(&ok); err != nil {
			return nil, err
		}
		if !ok {
			parent = nil
		}
	}
	free := name
	for i := 1; ; i++ {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE user_id = $1 AND parent_id IS NOT DISTINCT FROM $2
			AND name = $3 AND status = 'active' AND trashed_at IS NULL)`, userID, parent, free).Scan(&taken); err != nil {
			return nil, err
		}
		if !taken {
			break
		}
		if i > 100 {
			return nil, ErrConflict
		}
		free = withSuffix(name, i)
	}
	// 先当作在回收站里放回去（不占名字），放进要放的文件夹（原来的不在了就是根目录），再改好名字拿出来
	if _, err := tx.Exec(ctx, `
		INSERT INTO files SELECT * FROM jsonb_populate_record(NULL::files,
			(SELECT file || jsonb_build_object('trashed_at', now(), 'status', 'active', 'parent_id', $2::uuid)
			 FROM purged_files WHERE id = $1))`, id, parent); err != nil {
		return nil, fmt.Errorf("restore file row: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO file_parts SELECT * FROM jsonb_populate_recordset(NULL::file_parts,
			(SELECT parts FROM purged_files WHERE id = $1))`, id); err != nil {
		return nil, fmt.Errorf("restore parts: %w", err)
	}
	f, err := scanFile(tx.QueryRow(ctx, `
		UPDATE files SET trashed_at = NULL, parent_id = $2, name = $3, updated_at = now()
		WHERE id = $1 RETURNING `+fileColumns, id, parent, free))
	if err != nil {
		return nil, mapErr(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM purged_files WHERE id = $1`, id); err != nil {
		return nil, err
	}
	return f, tx.Commit(ctx)
}

// withSuffix：照片.jpg → 照片 (恢复).jpg、照片 (恢复 2).jpg
func withSuffix(name string, i int) string {
	ext := ""
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		name, ext = name[:dot], name[dot:]
	}
	if i == 1 {
		return name + " (恢复)" + ext
	}
	return fmt.Sprintf("%s (恢复 %d)%s", name, i, ext)
}

// ShreddedPart 是彻底删除的文件在存储端留下的一个分块（主频道、备份频道各一处，备份可能没有）。
type ShreddedPart struct {
	ChannelID       int64
	MessageID       int64
	BackupChannelID *int64
	BackupMessageID *int64
	Created         time.Time
}

// ShredPurged 彻底删除一个已永久删除的文件：删掉 purged_files 里那一行，包裹好的文件密钥跟着没了，
// 存储端留下的分块从此谁也解不开，也不能再找回。返回分块位置，存储端还让删的话顺手删掉。
func (s *Store) ShredPurged(ctx context.Context, userID, id uuid.UUID) ([]ShreddedPart, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM purged_files WHERE id = $1 AND user_id = $2)`,
		id, userID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	rows, err := tx.Query(ctx, `
		SELECT (p->>'channel_id')::bigint, (p->>'message_id')::bigint,
		       (p->>'backup_channel_id')::bigint, (p->>'backup_message_id')::bigint,
		       COALESCE((p->>'created_at')::timestamptz, f.purged_at)
		FROM purged_files f, jsonb_array_elements(f.parts) p
		WHERE f.id = $1 AND f.user_id = $2`, id, userID)
	if err != nil {
		return nil, err
	}
	parts := []ShreddedPart{}
	for rows.Next() {
		var p ShreddedPart
		if err := rows.Scan(&p.ChannelID, &p.MessageID, &p.BackupChannelID, &p.BackupMessageID, &p.Created); err != nil {
			rows.Close()
			return nil, err
		}
		parts = append(parts, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM purged_files WHERE id = $1 AND user_id = $2`, id, userID); err != nil {
		return nil, err
	}
	return parts, tx.Commit(ctx)
}

// PurgedIDs 列出一个用户所有已永久删除的文件（全部彻底删除用）。
func (s *Store) PurgedIDs(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `SELECT id FROM purged_files WHERE user_id = $1 ORDER BY purged_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
