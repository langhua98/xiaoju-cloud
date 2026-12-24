package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/langhua98/xiaoju-cloud/internal/storage"
)

const (
	// upload.getFile 要求 offset/limit 按 4KB 对齐且不跨 1MB 边界；统一按 1MB 对齐读取最简单。
	chunkSize = 1 << 20
	// MTProto 上传分片大小，最大 512KB。
	uploadPartSize = 512 * 1024
	// file_reference 会过期，缓存的文档位置只用一段时间。
	locationTTL = 30 * time.Minute
)

type Driver struct {
	api     *tg.Client
	channel *tg.InputChannel
	threads int

	mu      sync.Mutex
	cache   map[int64]cachedLocation
	sources map[int64]*tg.InputChannel // Copy 用：别的频道（主频道）解析出来的 access_hash
}

type cachedLocation struct {
	loc     *tg.InputDocumentFileLocation
	size    int64
	expires time.Time
}

// New 解析频道并返回驱动。channelID 可以是 -100xxxxxxxxxx 形式，也可以是去掉前缀的裸 ID。
// Bot 必须已被加为该频道管理员（需要发消息、删消息权限）。
func New(ctx context.Context, api *tg.Client, channelID int64) (*Driver, error) {
	id := NormalizeChannelID(channelID)
	// Bot 账号可以用 access_hash=0 查询自己所在的频道，拿到真实 access_hash。
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: id}})
	if err != nil {
		return nil, fmt.Errorf("resolve channel %d: %w", id, err)
	}
	for _, chat := range res.GetChats() {
		if ch, ok := chat.(*tg.Channel); ok && ch.ID == id {
			return &Driver{
				api:     api,
				channel: ch.AsInput(),
				threads: 4,
				cache:   make(map[int64]cachedLocation),
			}, nil
		}
	}
	return nil, fmt.Errorf("channel %d not found (is the bot an admin of it?)", id)
}

func (d *Driver) Name() string { return "telegram" }

func (d *Driver) Put(ctx context.Context, req storage.PutRequest) (storage.Location, error) {
	up := uploader.NewUploader(d.api).WithPartSize(uploadPartSize).WithThreads(d.threads)
	file, err := up.Upload(ctx, uploader.NewUpload(req.Name, req.Body, req.Size))
	if err != nil {
		return storage.Location{}, fmt.Errorf("upload part: %w", err)
	}

	randomID, err := randomInt64()
	if err != nil {
		return storage.Location{}, err
	}
	updates, err := d.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerChannel{ChannelID: d.channel.ChannelID, AccessHash: d.channel.AccessHash},
		Media: &tg.InputMediaUploadedDocument{
			File:       file,
			MimeType:   "application/octet-stream",
			ForceFile:  true,
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: req.Name}},
		},
		Message:  req.Caption,
		RandomID: randomID,
	})
	if err != nil {
		return storage.Location{}, fmt.Errorf("send media: %w", err)
	}
	msgID, err := extractMessageID(updates, randomID)
	if err != nil {
		return storage.Location{}, err
	}
	return storage.Location{ChannelID: d.channel.ChannelID, MessageID: int64(msgID)}, nil
}

// Copy 把另一个频道里的一条消息复制到本频道：messages.forwardMessages 加 drop_author（不带「转发自」，说明照留），
// 在 Telegram 机房里完成，不经过本机的上传带宽。这个 Bot 必须能读来源频道（被加进了那个频道）。
func (d *Driver) Copy(ctx context.Context, src storage.Location) (storage.Location, int64, error) {
	from, err := d.source(ctx, src.ChannelID)
	if err != nil {
		return storage.Location{}, 0, err
	}
	randomID, err := randomInt64()
	if err != nil {
		return storage.Location{}, 0, err
	}
	updates, err := d.api.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
		FromPeer:   &tg.InputPeerChannel{ChannelID: from.ChannelID, AccessHash: from.AccessHash},
		ID:         []int{int(src.MessageID)},
		RandomID:   []int64{randomID},
		ToPeer:     &tg.InputPeerChannel{ChannelID: d.channel.ChannelID, AccessHash: d.channel.AccessHash},
		DropAuthor: true,
	})
	if err != nil {
		return storage.Location{}, 0, fmt.Errorf("forward message: %w", err)
	}
	msgID, err := extractMessageID(updates, randomID)
	if err != nil {
		return storage.Location{}, 0, err
	}
	return storage.Location{ChannelID: d.channel.ChannelID, MessageID: int64(msgID)}, documentSize(updates, msgID), nil
}

// source 解析来源频道（Bot 用 access_hash=0 能查到自己所在的频道），解析过的记住。
func (d *Driver) source(ctx context.Context, channelID int64) (*tg.InputChannel, error) {
	id := NormalizeChannelID(channelID)
	d.mu.Lock()
	ch := d.sources[id]
	d.mu.Unlock()
	if ch != nil {
		return ch, nil
	}
	res, err := d.api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: id}})
	if err != nil {
		return nil, fmt.Errorf("resolve source channel %d (is this bot in it?): %w", id, err)
	}
	for _, chat := range res.GetChats() {
		if c, ok := chat.(*tg.Channel); ok && c.ID == id {
			ch = c.AsInput()
		}
	}
	if ch == nil {
		return nil, fmt.Errorf("source channel %d not visible to this bot (add it to that channel)", id)
	}
	d.mu.Lock()
	if d.sources == nil {
		d.sources = map[int64]*tg.InputChannel{}
	}
	d.sources[id] = ch
	d.mu.Unlock()
	return ch, nil
}

// documentSize 从 updates 里找到消息 msgID 的文件大小；找不到返回 -1。
func documentSize(updates tg.UpdatesClass, msgID int) int64 {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, upd := range list {
		u, ok := upd.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		m, ok := u.Message.(*tg.Message)
		if !ok || m.ID != msgID {
			continue
		}
		if media, ok := m.Media.(*tg.MessageMediaDocument); ok {
			if doc, ok := media.Document.(*tg.Document); ok {
				return doc.Size
			}
		}
	}
	return -1
}

func (d *Driver) ReadRange(ctx context.Context, loc storage.Location, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, errors.New("telegram: invalid range")
	}
	return newRangeReader(ctx, d.getChunk, loc.MessageID, offset, length), nil
}

func (d *Driver) Delete(ctx context.Context, locs []storage.Location) error {
	ids := make([]int, 0, len(locs))
	for _, l := range locs {
		ids = append(ids, int(l.MessageID))
	}
	for start := 0; start < len(ids); start += 100 {
		end := min(start+100, len(ids))
		if _, err := d.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: d.channel, ID: ids[start:end],
		}); err != nil {
			return deleteError(err)
		}
	}
	d.forget(locs)
	return nil
}

// deleteError：MESSAGE_DELETE_FORBIDDEN 是 Bot 只能删 48 小时以内的消息（或者 Bot 没有删除权限），
// 再试也没用，标成 storage.ErrUndeletable。
func deleteError(err error) error {
	if tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") {
		return fmt.Errorf("%w: delete messages: %v", storage.ErrUndeletable, err)
	}
	return fmt.Errorf("delete messages: %w", err)
}

// forget 丢掉这些消息的下载位置缓存（消息删掉了）。
func (d *Driver) forget(locs []storage.Location) {
	d.mu.Lock()
	for _, l := range locs {
		delete(d.cache, l.MessageID)
	}
	d.mu.Unlock()
}

const (
	listBatch = 100 // channels.getMessages 单次最多 100 个 ID
	// 已扫过已知最大 ID 后，连续这么多批（500 个 ID）都没有任何消息才认为到头了
	listEmptyBatches = 5
)

// List 按消息 ID 从 1 开始逐批扫描频道（Bot 不能调用 messages.getHistory），回调其中的文档消息。
// 已删除的消息（MessageEmpty）和服务消息跳过。
func (d *Driver) List(ctx context.Context, minMessageID int64, fn func(storage.Object) error) error {
	empty := 0
	for start := 1; ; start += listBatch {
		ids := make([]tg.InputMessageClass, listBatch)
		for i := range ids {
			ids[i] = &tg.InputMessageID{ID: start + i}
		}
		res, err := d.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: d.channel, ID: ids})
		if err != nil {
			return fmt.Errorf("list messages from %d: %w", start, err)
		}
		msgs, ok := res.(*tg.MessagesChannelMessages)
		if !ok {
			return fmt.Errorf("unexpected getMessages result %T", res)
		}
		found := false
		for _, m := range msgs.Messages {
			switch msg := m.(type) {
			case *tg.MessageService:
				found = true
			case *tg.Message:
				found = true
				if obj, ok := documentObject(d.channel.ChannelID, msg); ok {
					if err := fn(obj); err != nil {
						return err
					}
				}
			}
		}
		if found {
			empty = 0
		} else if empty++; empty >= listEmptyBatches && int64(start+listBatch) > minMessageID {
			return nil
		}
	}
}

func documentObject(channelID int64, msg *tg.Message) (storage.Object, bool) {
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return storage.Object{}, false
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return storage.Object{}, false
	}
	obj := storage.Object{
		Location: storage.Location{ChannelID: channelID, MessageID: int64(msg.ID)},
		Size:     doc.Size,
		Created:  time.Unix(int64(msg.Date), 0),
	}
	for _, a := range doc.Attributes {
		if fa, ok := a.(*tg.DocumentAttributeFilename); ok {
			obj.Name = fa.FileName
		}
	}
	return obj, true
}

// location 返回消息中文档的下载位置，带缓存；refresh=true 时强制重新获取（file_reference 过期时）。
func (d *Driver) location(ctx context.Context, msgID int64, refresh bool) (*tg.InputDocumentFileLocation, error) {
	d.mu.Lock()
	c, ok := d.cache[msgID]
	d.mu.Unlock()
	if ok && !refresh && time.Now().Before(c.expires) {
		return c.loc, nil
	}

	res, err := d.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: d.channel,
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: int(msgID)}},
	})
	if err != nil {
		return nil, fmt.Errorf("get message %d: %w", msgID, err)
	}
	msgs, ok := res.(*tg.MessagesChannelMessages)
	if !ok || len(msgs.Messages) == 0 {
		return nil, storage.ErrNotFound
	}
	msg, ok := msgs.Messages[0].(*tg.Message)
	if !ok {
		return nil, storage.ErrNotFound // 已删除的消息会返回 MessageEmpty
	}
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil, storage.ErrNotFound
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return nil, storage.ErrNotFound
	}
	loc := &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}

	d.mu.Lock()
	d.cache[msgID] = cachedLocation{loc: loc, size: doc.Size, expires: time.Now().Add(locationTTL)}
	d.mu.Unlock()
	return loc, nil
}

// getChunk 下载从 alignedOffset（1MB 对齐）开始的最多 1MB 数据，file_reference 过期时刷新一次重试。
func (d *Driver) getChunk(ctx context.Context, msgID, alignedOffset int64) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		loc, err := d.location(ctx, msgID, attempt > 0)
		if err != nil {
			return nil, err
		}
		res, err := d.api.UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: loc,
			Offset:   alignedOffset,
			Limit:    chunkSize,
		})
		if err != nil {
			if attempt == 0 && tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") {
				continue
			}
			return nil, fmt.Errorf("get file: %w", err)
		}
		f, ok := res.(*tg.UploadFile)
		if !ok {
			return nil, fmt.Errorf("unexpected getFile result %T", res)
		}
		return f.Bytes, nil
	}
}

// rangeReader 按 1MB 对齐块读取 [pos, end)，同时下载后面的几块（预读），按顺序交给调用方。
// 以前是一块下完再下一块，每块都要等一次 Telegram 的往返；看视频、下载大文件时速度卡在这上面。
// 思路参考 Teldrive 1.x（github.com/tgdrive/teldrive，MIT 许可）的 internal/reader/tg_reader.go：
// 它每次并发下载 4 块。这里改成滑动窗口，并且从 1 块开始、读得越多窗口越大：缩略图、视频探测这类
// 只读一小段的请求不会白白多下好几 MB。
type rangeReader struct {
	ctx      context.Context
	cancel   context.CancelFunc
	fetch    chunkFetcher
	msgID    int64
	pos      int64 // 下一个交给调用方的字节
	end      int64
	next     int64 // 下一个要开始下载的块（1MB 对齐）
	got      int   // 已经收到的块数
	inflight []chan fetchedChunk
	buf      []byte // 当前块中从 pos 开始尚未消费的数据
}

// chunkFetcher 下载从 alignedOffset（1MB 对齐）开始的最多 1MB 数据。
type chunkFetcher func(ctx context.Context, msgID, alignedOffset int64) ([]byte, error)

type fetchedChunk struct {
	off  int64
	data []byte
	err  error
}

// readAhead 是一个读取流最多同时下载的块数（Teldrive 默认也是 4）。
const readAhead = 4

func newRangeReader(ctx context.Context, fetch chunkFetcher, msgID, offset, length int64) *rangeReader {
	ctx, cancel := context.WithCancel(ctx)
	aligned, _ := alignChunk(offset)
	return &rangeReader{ctx: ctx, cancel: cancel, fetch: fetch, msgID: msgID, pos: offset, end: offset + length, next: aligned}
}

func (r *rangeReader) Read(p []byte) (int, error) {
	if r.pos >= r.end {
		return 0, io.EOF
	}
	if len(r.buf) == 0 {
		r.schedule()
		var c fetchedChunk
		select {
		case c = <-r.inflight[0]:
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
		r.inflight = r.inflight[1:]
		if c.err != nil {
			r.cancel()
			return 0, c.err
		}
		aligned, skip := alignChunk(r.pos)
		// 上一块比 1MB 短（文档提前结束）：后面预读的块对不上位置
		if c.off != aligned || int64(len(c.data)) <= skip {
			r.cancel()
			return 0, io.ErrUnexpectedEOF
		}
		r.buf = c.data[skip:]
		r.got++
		r.schedule()
	}
	n := copy(p, r.buf[:min(int64(len(r.buf)), r.end-r.pos)])
	r.buf = r.buf[n:]
	r.pos += int64(n)
	return n, nil
}

// schedule 补足正在下载的块：窗口 1、2、4……，最多 readAhead 块，不超过要读的范围。
func (r *rangeReader) schedule() {
	window := min(readAhead, 1<<min(r.got, 3))
	for len(r.inflight) < window && r.next < r.end {
		ch := make(chan fetchedChunk, 1)
		off := r.next
		go func() {
			data, err := r.fetch(r.ctx, r.msgID, off)
			ch <- fetchedChunk{off: off, data: data, err: err}
		}()
		r.inflight = append(r.inflight, ch)
		r.next += chunkSize
	}
}

// Close 停掉还在下载的块。
func (r *rangeReader) Close() error {
	r.cancel()
	return nil
}

// alignChunk 返回包含 offset 的 1MB 对齐块起点，以及 offset 在块内的偏移。
func alignChunk(offset int64) (aligned, skip int64) {
	aligned = offset - offset%chunkSize
	return aligned, offset - aligned
}

// NormalizeChannelID 把 Bot API 风格的 -100xxxxxxxxxx 转成 MTProto 使用的裸频道 ID。
func NormalizeChannelID(id int64) int64 {
	if id >= 0 {
		return id
	}
	s := strconv.FormatInt(-id, 10)
	if strings.HasPrefix(s, "100") && len(s) > 3 {
		if n, err := strconv.ParseInt(s[3:], 10, 64); err == nil {
			return n
		}
	}
	return -id
}

// extractMessageID 从 sendMedia 返回的 updates 中找出新消息的 ID。
func extractMessageID(updates tg.UpdatesClass, randomID int64) (int, error) {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	case *tg.UpdateShort:
		list = []tg.UpdateClass{u.Update}
	default:
		return 0, fmt.Errorf("unexpected updates type %T", updates)
	}
	for _, upd := range list {
		if u, ok := upd.(*tg.UpdateMessageID); ok && u.RandomID == randomID {
			return u.ID, nil
		}
	}
	for _, upd := range list {
		if u, ok := upd.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := u.Message.(*tg.Message); ok {
				return m.ID, nil
			}
		}
	}
	return 0, errors.New("message id not found in updates")
}

func randomInt64() (int64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(b[:])), nil
}

// Pin 置顶（或取消置顶）一条消息，不通知频道成员。
func (d *Driver) Pin(ctx context.Context, loc storage.Location, unpin bool) error {
	_, err := d.api.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
		Silent: true,
		Unpin:  unpin,
		Peer:   &tg.InputPeerChannel{ChannelID: d.channel.ChannelID, AccessHash: d.channel.AccessHash},
		ID:     int(loc.MessageID),
	})
	if err != nil && unpin && tgerr.Is(err, "MESSAGE_ID_INVALID") {
		return nil // 消息已经删了
	}
	return err
}

// Pinned 返回频道最新置顶的文档消息和它的说明。
func (d *Driver) Pinned(ctx context.Context) (storage.Object, string, error) {
	full, err := d.api.ChannelsGetFullChannel(ctx, d.channel)
	if err != nil {
		return storage.Object{}, "", fmt.Errorf("get channel: %w", err)
	}
	cf, ok := full.FullChat.(*tg.ChannelFull)
	if !ok {
		return storage.Object{}, "", fmt.Errorf("unexpected full chat %T", full.FullChat)
	}
	id, ok := cf.GetPinnedMsgID()
	if !ok || id == 0 {
		return storage.Object{}, "", storage.ErrNotFound
	}
	res, err := d.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: d.channel, ID: []tg.InputMessageClass{&tg.InputMessageID{ID: id}},
	})
	if err != nil {
		return storage.Object{}, "", fmt.Errorf("get message %d: %w", id, err)
	}
	msgs, ok := res.(*tg.MessagesChannelMessages)
	if !ok || len(msgs.Messages) == 0 {
		return storage.Object{}, "", storage.ErrNotFound
	}
	msg, ok := msgs.Messages[0].(*tg.Message)
	if !ok {
		return storage.Object{}, "", storage.ErrNotFound
	}
	obj, ok := documentObject(d.channel.ChannelID, msg)
	if !ok {
		return storage.Object{}, "", storage.ErrNotFound
	}
	return obj, msg.Message, nil
}
