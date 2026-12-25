package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/crypto"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
)

// 手机自己加密的上传（App 打开时、夜里充电时的备份走这条路）：
//
//  1. StartSealed：手机给出它随机生成的文件密钥，这里用主密钥包起来，建一条 uploading 的记录；
//  2. 手机按 PartSize 切块、每块用文件密钥和随机 IV 做 AES-CTR（和 sealPart 一样），把密文传给机房的中转，
//     中转写进 Telegram 主频道、给每块签一张收据（见 internal/relay/upload.go）；
//  3. FinishSealed：收据核对过以后（api 层），记下分块位置、激活文件。备份频道照常由后台同步复制。
//
// 云盘在家里电脑上，家里宽带上传只有几 Mbps；这样照片不经过家里电脑，中转也只见到密文。

// ErrBadParts：手机交来的分块对不上（缺块、大小不对、IV 不对）。
var ErrBadParts = errors.New("parts do not add up to the file")

// PartSize 是分块大小（手机按它切块）。
func (s *Service) PartSize() int64 { return s.partSize }

// SealedStart 是 StartSealed 的参数。
type SealedStart struct {
	UserID   uuid.UUID
	ParentID *uuid.UUID
	Name     string
	Mime     string
	TakenAt  *time.Time
	DEK      []byte // 手机生成的文件密钥（32 字节）
}

// StartSealed 建一条 uploading 的文件记录（重名返回 meta.ErrConflict，调用方换名字再试）。
// 6 小时没传完的由 CleanupStaleUploads 清掉。
func (s *Service) StartSealed(ctx context.Context, req SealedStart) (*meta.File, error) {
	if len(req.DEK) != crypto.KeySize {
		return nil, fmt.Errorf("file key must be %d bytes", crypto.KeySize)
	}
	wrapped, err := crypto.WrapKey(s.masterKey, req.DEK)
	if err != nil {
		return nil, err
	}
	return s.store.CreateUpload(ctx, &meta.File{
		UserID: req.UserID, ParentID: req.ParentID, Name: req.Name, Mime: req.Mime, DEKWrapped: wrapped, TakenAt: req.TakenAt,
	})
}

// SealedPart 是中转写好的一个分块（收据已经核对过）。
type SealedPart struct {
	No        int
	IV        []byte
	Size      int64  // 密文大小（等于明文大小）
	SHA256    []byte // 密文的 SHA-256（中转算的）
	ChannelID int64
	MessageID int64
}

// FinishSealed 记下分块、激活文件。size、sum 是整个文件明文的大小和 SHA-256（手机算的）。
// 分块必须是 0..n-1 连续的，除最后一块外都是 PartSize 那么大，加起来等于 size。
func (s *Service) FinishSealed(ctx context.Context, userID, fileID uuid.UUID, size int64, sum []byte, parts []SealedPart) (*meta.File, error) {
	f, err := s.store.GetUploading(ctx, userID, fileID)
	if err != nil {
		return nil, err
	}
	if f.Type != meta.TypeFile {
		return nil, meta.ErrNotFound
	}
	if len(sum) != 32 {
		return nil, fmt.Errorf("%w: sha256 must be 32 bytes", ErrBadParts)
	}
	var total int64
	for i, p := range parts {
		last := i == len(parts)-1
		switch {
		case p.No != i:
			return nil, fmt.Errorf("%w: part %d is missing", ErrBadParts, i)
		case len(p.IV) != crypto.IVSize || len(p.SHA256) != 32:
			return nil, fmt.Errorf("%w: part %d has a bad iv or sha256", ErrBadParts, i)
		case p.Size <= 0 && !(last && i == 0 && size == 0), p.Size > s.partSize, !last && p.Size != s.partSize:
			return nil, fmt.Errorf("%w: part %d has %d bytes", ErrBadParts, i, p.Size)
		}
		total += p.Size
	}
	if total != size || len(parts) == 0 && size != 0 {
		return nil, fmt.Errorf("%w: parts have %d bytes, file has %d", ErrBadParts, total, size)
	}
	// 手机上次交到一半断了、又交了一次：已经记下的分块跳过（位置一样才算）
	have, err := s.store.ListParts(ctx, fileID)
	if err != nil {
		return nil, err
	}
	known := map[int]meta.Part{}
	for _, p := range have {
		known[p.PartNo] = p
	}
	for _, p := range parts {
		if k, ok := known[p.No]; ok {
			if k.MessageID != p.MessageID || k.ChannelID != p.ChannelID {
				return nil, fmt.Errorf("%w: part %d was already recorded at another place", ErrBadParts, p.No)
			}
			continue
		}
		if err := s.store.AddPart(ctx, &meta.Part{
			FileID: fileID, PartNo: p.No, Storage: s.driver.Name(), ChannelID: p.ChannelID, MessageID: p.MessageID,
			Size: p.Size, IV: p.IV, SHA256: p.SHA256,
		}); err != nil {
			return nil, err
		}
	}
	done, err := s.store.ActivateFile(ctx, fileID, size, sum)
	if err != nil {
		return nil, err
	}
	if s.backup != nil {
		s.kickBackup()
	}
	s.queueThumbnail(done)
	if fn := s.onUploaded.Load(); fn != nil && done != nil {
		go (*fn)(done)
	}
	return done, nil
}
