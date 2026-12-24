// Package storage 定义存储驱动接口。驱动只负责存取"不透明的加密分块"，
// 目录、文件名、分块映射等元数据全部由数据库管理。
package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

// Location 指向一个已存储的分块。对 Telegram 来说就是 频道ID + 消息ID。
type Location struct {
	ChannelID int64
	MessageID int64
}

type PutRequest struct {
	Name    string    // 分块在存储端的文件名，如 <file-uuid>.part0001
	Caption string    // 附加信息（Telegram 写入消息说明，用于灾难时重建元数据）
	Body    io.Reader // 加密后的分块内容
	Size    int64
}

type Driver interface {
	// Name 驱动名，写入 file_parts.storage。
	Name() string
	Put(ctx context.Context, req PutRequest) (Location, error)
	// ReadRange 读取分块 [offset, offset+length) 范围的字节。
	ReadRange(ctx context.Context, loc Location, offset, length int64) (io.ReadCloser, error)
	Delete(ctx context.Context, locs []Location) error
}

var ErrNotFound = errors.New("storage: part not found")

// Copier 是能在存储端直接复制别处一个分块的驱动：Telegram 上是把主频道的消息转发（不带「转发自」）到备份频道，
// 在 Telegram 机房里完成，不用先下载再上传（云盘在家里电脑上时，上传带宽只有几 Mbps）。
// 返回新分块的位置和存储端看到的大小；来源读不到（比如这个 Bot 不在主频道里）时返回错误，调用方改用下载再上传。
type Copier interface {
	Copy(ctx context.Context, src Location) (Location, int64, error)
}

// ErrUndeletable：存储端不让删这些分块了。Telegram 只让 Bot 删 48 小时以内发的消息
// （官方限制，管理员 Bot 也一样），回收站放满 30 天再删时一定会碰到。
// 分块是用文件自己的密钥加密的，密钥只在数据库里：删掉文件记录以后，留在频道里的分块谁也读不出来。
var ErrUndeletable = errors.New("storage: parts can no longer be deleted")

// Object 是存储端实际存在的一个分块，用于对账。
type Object struct {
	Location
	Name    string // 上传时的文件名（PutRequest.Name）；不是本程序上传的为空
	Size    int64
	Created time.Time
}

// Lister 是可以列出全部已存储分块的驱动（对账、清理残块用）。
type Lister interface {
	// List 逐个回调存储端的分块。minMessageID 是已知存在的最大消息 ID，
	// 实现至少要扫描到这里，避免因为中间有大段被删除的消息而提前停止。
	// 扫描出错时返回错误，调用方必须把结果当作不完整。
	List(ctx context.Context, minMessageID int64, fn func(Object) error) error
}

// Lane 标出一个请求是谁发起的，让驱动把不同来源的流量分给不同的 Bot（见 telegram.Pool）。
type Lane int

const (
	LaneDefault Lane = iota // 网页、手机备份、后台任务
	LaneAgent               // AI agent 接口（/api/agent/v1、/mcp）
)

type laneKey struct{}

// WithLane 给 ctx 标上来源。
func WithLane(ctx context.Context, l Lane) context.Context {
	return context.WithValue(ctx, laneKey{}, l)
}

// LaneOf 返回 ctx 标的来源；没标时是 LaneDefault。
func LaneOf(ctx context.Context) Lane {
	l, _ := ctx.Value(laneKey{}).(Lane)
	return l
}

// Pinner 是能置顶消息的驱动（Telegram）。数据库备份文件直接发进频道并置顶：数据库丢了，
// 不靠数据库也能从置顶消息找到最新的备份。
type Pinner interface {
	// Pin 置顶一条消息（不通知频道成员）；unpin 为 true 时取消置顶。
	Pin(ctx context.Context, loc Location, unpin bool) error
	// Pinned 返回最新置顶的那条文档消息和它的说明；没有置顶的文档消息时返回 ErrNotFound。
	Pinned(ctx context.Context) (Object, string, error)
}
