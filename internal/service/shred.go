package service

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
)

// 彻底删除（加密粉碎）：「永久删除」只把文件从目录里拿掉，记录和包裹好的文件密钥留在 purged_files，可以找回。
// 彻底删除再把这一行删掉：每个文件的分块是用它自己的随机密钥加密的（AES-CTR），密钥一没，
// Telegram 频道里留下的分块就只是一堆谁也解不开的密文，不用真的去删消息。
//
// Telegram 只让 Bot 删 48 小时以内的消息，所以只有新近上传的分块会顺手从两个频道里删掉，
// 其余的留在频道里（删不掉，也读不出来）。旧的数据库备份里还有这把密钥（用主密钥包着），
// 要让它们也作废，换一次主密钥（见 rekey.go 和 README「更换主密钥」）。

// shredDeleteWindow：比 48 小时留一点余量；更早的消息 Telegram 不让 Bot 删，一起删会整批失败。
const shredDeleteWindow = 47 * time.Hour

// ShredPurged 彻底删除一个已永久删除的文件。删不掉存储端的消息不算失败（密钥已经销毁了）。
func (s *Service) ShredPurged(ctx context.Context, userID, id uuid.UUID) error {
	parts, err := s.store.ShredPurged(ctx, userID, id)
	if err != nil {
		return err
	}
	s.deleteRecentMessages(context.WithoutCancel(ctx), id, parts)
	return nil
}

// ShredAllPurged 彻底删除这个用户所有已永久删除的文件，返回删了几个。
func (s *Service) ShredAllPurged(ctx context.Context, userID uuid.UUID) (int, error) {
	ids, err := s.store.PurgedIDs(ctx, userID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if err := s.ShredPurged(ctx, userID, id); err != nil && !errors.Is(err, meta.ErrNotFound) {
			return n, err
		}
		n++
	}
	return n, nil
}

// deleteRecentMessages 删掉 48 小时以内发出的分块消息（主频道和备份频道），尽力而为，只记日志。
func (s *Service) deleteRecentMessages(ctx context.Context, fileID uuid.UUID, parts []meta.ShreddedPart) {
	cutoff := time.Now().Add(-shredDeleteWindow)
	var locs, backupLocs []storage.Location
	for _, p := range parts {
		if p.Created.Before(cutoff) {
			continue
		}
		locs = append(locs, storage.Location{ChannelID: p.ChannelID, MessageID: p.MessageID})
		if p.BackupMessageID != nil && p.BackupChannelID != nil {
			backupLocs = append(backupLocs, storage.Location{ChannelID: *p.BackupChannelID, MessageID: *p.BackupMessageID})
		}
	}
	if len(locs) > 0 {
		if err := s.driver.Delete(ctx, locs); err != nil {
			s.log.Info("shred: parts stay in the channel (unreadable without the key)", "file", fileID, "err", err)
		}
	}
	if len(backupLocs) > 0 && s.backup != nil {
		if err := s.backup.Delete(ctx, backupLocs); err != nil {
			s.log.Info("shred: backup parts stay in the channel (unreadable without the key)", "file", fileID, "err", err)
		}
	}
}
