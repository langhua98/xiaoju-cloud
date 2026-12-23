// Package rekey 更换主密钥：把数据库里所有用旧主密钥加密的东西改用新主密钥重新加密。
//
// 用主密钥加密的有：每个文件的密钥（files.dek_wrapped，包括还在上传的）、已永久删除的文件留着的密钥
// （purged_files.file 里的 dek_wrapped）、缩略图、谷歌云盘的授权令牌、格子口令规则。
// 数据库备份文件用的是从主密钥派生的密钥（dbdump.BackupKey），换了主密钥以后，之前的备份就再也解不开了：
// 这正是换主密钥的目的（旧备份里还留着彻底删除了的文件的密钥）。换完要马上做一次新备份。
//
// 全部在一个事务里做完，任何一处出错都不改。可以重复运行：已经是新主密钥加密的跳过。
package rekey

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/gdrive"
	"github.com/langhua98/xiaoju-cloud/internal/service"
)

// Result 各处改了多少（已经是新主密钥的不算）。
type Result struct {
	Files         int // 目录里的文件（含上传中的）
	Purged        int // 已永久删除、还能找回的文件
	Thumbnails    int
	DroppedThumbs int // 两把密钥都解不开的缩略图：删掉，之后会重新生成
	GDrive        int
	Grid          int
}

// Changed 有没有改动。
func (r Result) Changed() int {
	return r.Files + r.Purged + r.Thumbnails + r.DroppedThumbs + r.GDrive + r.Grid
}

// ErrUnknownKey 有东西新旧主密钥都解不开：多半是旧主密钥填错了。
var ErrUnknownKey = errors.New("rekey: data encrypted with neither the old nor the new master key")

// Run 把 oldKey 加密的东西改用 newKey 加密。
func Run(ctx context.Context, pool *pgxpool.Pool, oldKey, newKey []byte) (Result, error) {
	var res Result
	if len(oldKey) != crypto.KeySize || len(newKey) != crypto.KeySize {
		return res, errors.New("rekey: master keys must be 32 bytes")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer tx.Rollback(ctx)

	// reseal：新主密钥能解开的返回 nil（不用改）；旧主密钥能解开的用新主密钥重新加密。
	reseal := func(sealed, aad []byte) ([]byte, error) {
		if _, err := crypto.Open(newKey, sealed, aad); err == nil {
			return nil, nil
		}
		plain, err := crypto.Open(oldKey, sealed, aad)
		if err != nil {
			return nil, ErrUnknownKey
		}
		return crypto.Seal(newKey, plain, aad)
	}

	// 1. 文件密钥
	type row struct {
		id     uuid.UUID
		sealed []byte
	}
	collect := func(sql string) ([]row, error) {
		rows, err := tx.Query(ctx, sql)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			var x row
			err := r.Scan(&x.id, &x.sealed)
			return x, err
		})
	}
	files, err := collect(`SELECT id, dek_wrapped FROM files WHERE dek_wrapped IS NOT NULL`)
	if err != nil {
		return res, err
	}
	for _, f := range files {
		out, err := reseal(f.sealed, nil)
		if err != nil {
			return res, fmt.Errorf("file %s: %w", f.id, err)
		}
		if out == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE files SET dek_wrapped = $2 WHERE id = $1`, f.id, out); err != nil {
			return res, err
		}
		res.Files++
	}

	// 2. 已永久删除的文件：files 的整行存成 jsonb，bytea 在里面是 "\x…" 的十六进制
	purged, err := collect(`SELECT id, decode(substr(file->>'dek_wrapped', 3), 'hex') FROM purged_files
		WHERE file->>'dek_wrapped' IS NOT NULL`)
	if err != nil {
		return res, err
	}
	for _, f := range purged {
		out, err := reseal(f.sealed, nil)
		if err != nil {
			return res, fmt.Errorf("purged file %s: %w", f.id, err)
		}
		if out == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE purged_files SET file = jsonb_set(file, '{dek_wrapped}', to_jsonb($2::bytea))
			WHERE id = $1`, f.id, out); err != nil {
			return res, err
		}
		res.Purged++
	}

	// 3. 缩略图（可能有上万张，按 500 张一批读）：解不开的删掉（随时能重新生成），不为它挡住整次更换
	var after uuid.UUID
	for {
		rows, err := tx.Query(ctx, `SELECT file_id, data FROM thumbnails WHERE file_id > $1 ORDER BY file_id LIMIT 500`, after)
		if err != nil {
			return res, err
		}
		thumbs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			var x row
			err := r.Scan(&x.id, &x.sealed)
			return x, err
		})
		if err != nil {
			return res, err
		}
		if len(thumbs) == 0 {
			break
		}
		after = thumbs[len(thumbs)-1].id
		for _, t := range thumbs {
			out, err := reseal(t.sealed, service.ThumbAAD(t.id))
			if errors.Is(err, ErrUnknownKey) {
				if _, err := tx.Exec(ctx, `DELETE FROM thumbnails WHERE file_id = $1`, t.id); err != nil {
					return res, err
				}
				res.DroppedThumbs++
				continue
			}
			if err != nil {
				return res, err
			}
			if out == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE thumbnails SET data = $2 WHERE file_id = $1`, t.id, out); err != nil {
				return res, err
			}
			res.Thumbnails++
		}
	}

	// 4. 谷歌云盘授权令牌
	accts, err := collect(`SELECT user_id, refresh_sealed FROM gdrive_accounts`)
	if err != nil {
		return res, err
	}
	for _, a := range accts {
		out, err := reseal(a.sealed, []byte(gdrive.RefreshAAD))
		if err != nil {
			return res, fmt.Errorf("google drive account: %w", err)
		}
		if out == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE gdrive_accounts SET refresh_sealed = $2 WHERE user_id = $1`, a.id, out); err != nil {
			return res, err
		}
		res.GDrive++
	}

	// 5. 格子口令规则（只有一行）
	var grid []byte
	err = tx.QueryRow(ctx, `SELECT rule_wrapped FROM grid_rule WHERE id = 1`).Scan(&grid)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return res, err
	default:
		out, err := reseal(grid, nil)
		if err != nil {
			return res, fmt.Errorf("grid passcode: %w", err)
		}
		if out != nil {
			if _, err := tx.Exec(ctx, `UPDATE grid_rule SET rule_wrapped = $1 WHERE id = 1`, out); err != nil {
				return res, err
			}
			res.Grid++
		}
	}

	return res, tx.Commit(ctx)
}
