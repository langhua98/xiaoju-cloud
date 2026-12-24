package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/tags"
	"github.com/langhua98/xiaoju-cloud/internal/thumb"
)

// 自动标签（internal/tags）：照片、视频在生成缩略图时顺便打（拍摄地、设备要读文件里的元数据，这时已经读了）；
// 其他文件上传完当场打（只看名字和类型）。之前上传的在服务启动后由 BackfillTags 补上。

// tagFile 按文件名、类型和元数据 m（没有时为 nil）给文件打标签，顺便记下拍摄坐标。
func (s *Service) tagFile(ctx context.Context, f *meta.File, m *thumb.Meta) {
	ts := tags.For(f.Name, f.Mime, m)
	out := make([]meta.FileTag, len(ts))
	for i, t := range ts {
		out[i] = meta.FileTag{Name: t.Name, Kind: t.Kind}
	}
	var geo *meta.Geo
	if m != nil && m.HasGPS {
		geo = &meta.Geo{Lat: m.Lat, Lon: m.Lon}
	}
	if err := s.store.SetTags(ctx, f.ID, out, geo, tags.Version); err != nil && ctx.Err() == nil {
		s.log.Warn("saving tags failed; will retry after restart", "file", f.ID, "err", err)
	}
}

func isMedia(f *meta.File) bool {
	return strings.HasPrefix(f.Mime, "image/") || strings.HasPrefix(f.Mime, "video/")
}

// BackfillTags 给还没打标签（或者是旧规则打的）文件补打标签，一个接一个，做完一遍就结束；服务启动时在后台调用一次。
// 照片只读 EXIF 那一小段、视频只读索引，不重新生成缩略图。读文件出错的跳过，下次启动再试。
func (s *Service) BackfillTags(ctx context.Context) {
	var (
		afterCreated         time.Time
		afterID              uuid.UUID
		done, failed, misses int
	)
	for ctx.Err() == nil {
		files, err := s.store.ListTagBackfill(ctx, tags.Version, afterCreated, afterID, 100)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("tag backfill stopped", "err", err)
			}
			return
		}
		if len(files) == 0 {
			break
		}
		if afterCreated.IsZero() {
			s.log.Info("tag backfill started")
		}
		for _, f := range files {
			afterCreated, afterID = f.CreatedAt, f.ID
			var m *thumb.Meta
			if isMedia(f) && s.thumbs != nil && s.thumbs.gen.Supported(f.Mime) {
				m, err = s.readMeta(ctx, f)
				switch {
				case errors.Is(err, thumb.ErrNoThumbnail):
					m, err = nil, nil
					misses++
				case err != nil:
					if ctx.Err() != nil {
						return
					}
					failed++
					s.log.Info("reading media metadata failed; tags skipped until next start", "file", f.ID, "err", err)
					continue
				}
			}
			s.tagFile(ctx, f, m)
			done++
		}
	}
	if done+failed > 0 {
		s.log.Info("tag backfill finished", "tagged", done, "failed", failed, "unreadable", misses)
	}
}

// readMeta 读照片、视频的元数据，和生成缩略图共用名额（都要从 Telegram 拉数据）。
func (s *Service) readMeta(ctx context.Context, f *meta.File) (*thumb.Meta, error) {
	t := s.thumbs
	select {
	case t.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-t.slots }()
	return t.gen.Meta(ctx, s.source(f))
}
