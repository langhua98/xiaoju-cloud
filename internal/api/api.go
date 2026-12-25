// Package api 提供 HTTP 接口。MVP 阶段只有一个管理员用户，用 Bearer Token 认证。
package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/langhua98/xiaoju-cloud/internal/auth"
	"github.com/langhua98/xiaoju-cloud/internal/gdrive"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/service"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
)

// downloadLinkTTL 是签名下载链接的有效期。
const downloadLinkTTL = 6 * time.Hour

type Server struct {
	svc         *service.Service
	userID      uuid.UUID
	token       string
	corsOrigins []string
	log         *slog.Logger
	passkeys    *auth.Passkeys
	grid        *auth.Grid
	sessions    *auth.Sessions
	views       *auth.Views // 每个会话看了几张照片、视频（格子口令抽查用）
	loc         *time.Location

	// 不需要认证的接口按 IP 限速（见 ratelimit.go）
	ingestLimit, ingestAskLimit, shareLimit, shareUnlockLimit, dropLimit, dropAskLimit, speedLimit *ipLimiter

	relay    *relayHub   // 即时信箱（小橘遥控用，见 relay.go）
	stream   *streamHub  // 直播通道（小橘遥控的实时画面，见 stream.go）
	notifier *notifier   // Telegram 提醒（小橘遥控的移动侦测，见 notify.go），nil = 没连 Telegram
	agents   *agentState // AI agent：每把令牌的限速、被拒次数、批量预演（见 agent.go）

	gdrive     *gdrive.Syncer // 谷歌云盘同步（见 gdrive.go），nil 时没有这个功能
	gdriveAuth gdriveStates   // 等着谷歌跳回来的授权
	publicURL  string

	act     activity // 正在进行的上传（部署前问一下，见 activity.go）
	started time.Time

	videoRelay *relayState // 视频中转（见 relay_upstream.go）；nil = 没配置
	sealedSums sync.Map    // 手机加密上传开始时报的大小和摘要（见 sealed.go），键是文件 ID
	load       *loadGuard  // 短请求排队、出错按接口汇总（见 overload.go）
}

type Options struct {
	UserID uuid.UUID
	Token  string
	// CORSOrigins 允许跨域调用 /api 的来源（如 GitHub Pages 上的前端），"*" 表示任意来源。
	// 认证只走请求头、不用 Cookie，所以放开来源不会带来 CSRF 风险。
	CORSOrigins []string
	Log         *slog.Logger
	// Passkeys 为 nil 时不启用刷脸（仅凭令牌访问）。
	Passkeys *auth.Passkeys
	// Grid 为 nil 时不支持格子口令。
	Grid *auth.Grid
	// Sessions 为 nil 时用令牌新建（作废名单只在内存里）。
	Sessions *auth.Sessions
	// Location 是用户所在的时区：快捷指令发来的拍摄日期（手机显示的当地时间）按它来比。nil 时用 UTC。
	Location *time.Location
	// GDrive 是谷歌云盘同步，nil 时网页上显示“没有配置”。
	GDrive *gdrive.Syncer
	// PublicURL 是服务端对外的地址（如 https://xxx.hf.space），谷歌授权完跳回来用；空时按请求的 Host 算。
	PublicURL string
	// Notify 发 Telegram 提醒（见 notify.go），nil = 没有提醒功能；NotifyChatID 默认发给谁（0 = 存储频道的创建者）。
	Notify       TelegramSender
	NotifyChatID int64
	// RelayURL 是视频中转的地址（XIAOJU_RELAY_URL，见 internal/relay）；空 = 不用中转。
	RelayURL string
}

func New(svc *service.Service, opt Options) *Server {
	sessions := opt.Sessions
	if sessions == nil {
		sessions = auth.NewSessions(opt.Token)
	}
	loc := opt.Location
	if loc == nil {
		loc = time.UTC
	}
	s := &Server{
		svc: svc, userID: opt.UserID, token: opt.Token, corsOrigins: opt.CORSOrigins, log: opt.Log,
		passkeys: opt.Passkeys, grid: opt.Grid, sessions: sessions, views: auth.NewViews(), loc: loc,
		// App 备份时每个文件先问一次“传过没有”再传（实况照片算两个），同时传好几个；以前每分钟 60 次、120 次，
		// 照片最多每秒传两张，网速再快也是这么多。现在放宽到每秒 10 个，知道地址的人也没法无限地发请求
		ingestLimit: newIPLimiter(600, 200), ingestAskLimit: newIPLimiter(600, 200),
		shareLimit: newIPLimiter(120, 60), shareUnlockLimit: newIPLimiter(10, 5),
		dropLimit: newIPLimiter(120, 60), dropAskLimit: newIPLimiter(60, 30),
		// 测速一次最多 8 个请求（4 次延迟 + 下载、上传各一到两次），连点几次也不被拦
		speedLimit: newIPLimiter(60, 30),
		agents:     newAgentState(),
		relay:      newRelayHub(),
		stream:     newStreamHub(),
		notifier:   newNotifier(opt.Notify, opt.NotifyChatID),
		gdrive:     opt.GDrive, publicURL: strings.TrimRight(opt.PublicURL, "/"),
		started:    time.Now(),
		videoRelay: newRelayState(opt.RelayURL, opt.Token),
		load:       newLoadGuard(),
	}
	if svc != nil {
		svc.SetOnUploaded(s.packageUploaded)
	}
	return s
}

// 接口按访问级别分三组：
//   - 文件接口：需要会话（令牌 + 刷脸后签发）；刷脸和格子口令都没开启时，仅凭令牌也可以（兼容旧客户端和脚本）。
//     开启格子口令后，照片、视频每看随机 3–7 张要先答一道格子题（mediaGate）
//   - 运维接口（统计、备份状态、对账）：令牌或会话都可以，不涉及文件内容，方便自动化诊断
//   - 登录接口：需要令牌（刷脸的几个接口已登录时用会话也可以）
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("xiaoju-cloud is running\n")) })

	api := http.NewServeMux()
	files := func(pattern string, h http.HandlerFunc) { api.Handle(pattern, s.requireSession(h)) }
	ops := func(pattern string, h http.HandlerFunc) { api.Handle(pattern, s.requireTokenOrSession(h)) }
	login := func(pattern string, h http.HandlerFunc) { api.Handle(pattern, s.requireToken(h)) }
	// 刷脸：登录时用令牌；已登录时（给本机加设备、敏感操作前重新刷脸）用会话也可以
	passkey := func(pattern string, h http.HandlerFunc) { api.Handle(pattern, s.requireTokenOrSession(h)) }

	files("POST /api/folders", s.createFolder)
	files("GET /api/folders/{id}/children", s.listChildren)
	files("POST /api/files", s.tracked(s.upload))
	files("POST /api/files/known", s.knownContent)
	files("GET /api/search", s.search)
	// 照片时间轴、按标签 / 地点看、地图（gallery.go）
	files("GET /api/folders/{id}/timeline", s.timeline)
	files("GET /api/tags", s.listTags)
	files("GET /api/library", s.library)
	files("GET /api/map", s.photoMap)
	files("GET /api/files/{id}/info", s.fileInfo)
	files("GET /api/duplicates", s.listDuplicates)
	files("POST /api/shares", s.createShare)
	files("GET /api/shares", s.listShares)
	files("DELETE /api/shares/{id}", s.deleteShare)
	files("POST /api/drops", s.createDrop)
	files("GET /api/drops", s.listDrops)
	files("DELETE /api/drops/{id}", s.deleteDrop)
	files("POST /api/uploads", s.tracked(s.startUpload))
	files("GET /api/uploads/{id}", s.uploadStatus)
	files("PUT /api/uploads/{id}", s.tracked(s.writeUpload))
	files("GET /api/files/{id}", s.getFile)
	files("GET /api/files/{id}/content", s.tracked(s.download))
	files("POST /api/files/{id}/link", s.createLink)
	files("DELETE /api/files/{id}", s.deleteFile)
	files("PATCH /api/files/{id}", s.patchFile)
	files("POST /api/files/{id}/restore", s.restoreFile)
	files("GET /api/trash", s.listTrash)
	files("GET /api/purged", s.listPurged)
	files("POST /api/purged/{id}/restore", s.restorePurged)
	files("DELETE /api/purged/{id}", s.shredPurged)
	files("DELETE /api/purged", s.shredAllPurged)
	files("GET /api/auth/passkeys", s.listPasskeys)
	files("DELETE /api/auth/passkeys/{id}", s.deletePasskey)
	files("POST /api/auth/passkeys/add-code", s.newAddCode)
	files("GET /api/auth/grid", s.gridStatus)
	files("POST /api/auth/grid/setup/begin", s.gridSetupBegin)
	files("POST /api/auth/grid/setup/finish", s.gridSetupFinish)
	files("DELETE /api/auth/grid", s.gridDisable)
	files("POST /api/auth/grid/challenge", s.gridChallenge)
	files("POST /api/auth/grid/verify", s.gridVerify)
	files("POST /api/restore/grant", s.restoreGrant)
	// AI 助手：网页上管理 agent 令牌（agent_admin.go）；agent 自己用的接口（agent_files.go）带 agent 令牌，不走会话
	s.agentAdminRoutes(files)
	s.agentRoutes(api)
	s.gdriveRoutes(files, mux)
	s.sealedRoutes(files)

	ops("GET /api/backup/status", s.backupStatus)
	ops("POST /api/backup/db", s.startDBBackup)
	ops("GET /api/stats", s.stats)
	ops("GET /api/backup/phone", s.phoneBackup)
	// 对账：GET 只出报告；POST 执行修复和残块清理
	ops("GET /api/maintenance/reconcile", s.reconcile(false))
	ops("POST /api/maintenance/reconcile", s.reconcile(true))
	ops("GET /api/maintenance/activity", s.activityStatus)

	login("POST /api/auth/session", s.createSession)
	passkey("POST /api/auth/passkey/login/begin", s.passkeyLoginBegin)
	passkey("POST /api/auth/passkey/login/finish", s.passkeyLoginFinish)
	passkey("POST /api/auth/passkey/register/begin", s.passkeyRegisterBegin)
	passkey("POST /api/auth/passkey/register/finish", s.passkeyRegisterFinish)
	login("POST /api/auth/recovery/passkey", s.recoveryPasskey)

	// 批量上传（快捷指令）：不需要认证，只能往“相册”里添加文件，见 ingest.go
	api.HandleFunc("POST /api/ingest", s.limited(s.ingestLimit, s.tracked(s.ingest)))
	api.HandleFunc("OPTIONS /api/ingest", s.ingestPreflight)
	api.HandleFunc("GET /api/ingest/exists", s.limited(s.ingestAskLimit, s.ingestExists))
	// App 的断点续传（见 ingest_resumable.go）：后两个和网页的 /api/uploads/{id} 同一套，上传 ID 是随机的
	api.HandleFunc("POST /api/ingest/uploads", s.limited(s.ingestLimit, s.startIngestUpload))
	api.HandleFunc("GET /api/ingest/uploads/{id}", s.limited(s.ingestAskLimit, s.uploadStatus))
	api.HandleFunc("PUT /api/ingest/uploads/{id}", s.limited(s.ingestLimit, s.tracked(s.writeUpload)))
	api.HandleFunc("GET /api/ingest/names", s.limited(s.ingestAskLimit, s.ingestNames))
	api.HandleFunc("POST /api/ingest/plan", s.limited(s.ingestAskLimit, s.tracked(s.ingestPlan)))
	api.HandleFunc("POST /api/ingest/known", s.limited(s.ingestAskLimit, s.ingestKnown))
	// 分享链接：不需要认证，见 shares.go
	// 恢复到手机（App 用网页签发的恢复凭证），见 restore.go
	api.HandleFunc("GET /api/restore/list", s.requireRestore(s.restoreList))
	api.HandleFunc("GET /api/restore/files/{id}", s.requireRestore(s.restoreDownload))

	s.speedTestRoutes(api)

	api.HandleFunc("GET /api/s/{token}", s.limited(s.shareLimit, s.openShare))
	api.HandleFunc("POST /api/s/{token}/unlock", s.limited(s.shareUnlockLimit, s.unlockShare))

	mux.Handle("/api/", s.cors(api))
	// MCP（Streamable HTTP）：Claude 等 AI 直接当连接器接上，用 agent 令牌认证（见 mcp.go）
	mux.Handle("/mcp", s.cors(s.requireAgent(s.mcp)))
	// 签名下载链接不需要请求头认证，浏览器可以直接打开、<video> 可以直接播放。
	mux.HandleFunc("GET /dl/{id}", s.tracked(s.signedDownload))
	// 带上跨域头：网页的 Service Worker（web/sw.js）要看到状态码，才知道哪些缩略图能存下来
	mux.Handle("GET /thumb/{id}", s.cors(http.HandlerFunc(s.thumbnail)))
	mux.HandleFunc("GET /pv/{id}", s.signedPreview)
	// 视频中转来要索引（见 relay_upstream.go）
	mux.HandleFunc("GET /relay/files/{id}", s.relayIndex)
	// 分享直链：单个文件的分享不用打开分享页，点开就下载（见 shares.go 的 shareDirect）
	mux.HandleFunc("GET /d/{token}", s.limited(s.shareLimit, s.tracked(s.shareDirect)))
	mux.HandleFunc("GET /d/{token}/{name...}", s.limited(s.shareLimit, s.tracked(s.shareDirect)))
	// 上传链接（给 AI agent 用）：不需要认证，只能往链接的文件夹里传，见 drops.go
	mux.HandleFunc("GET /u/{token}", s.limited(s.dropAskLimit, s.dropPage))
	mux.HandleFunc("GET /u/{token}/{$}", s.limited(s.dropAskLimit, s.dropPage))
	mux.HandleFunc("POST /u/{token}", s.limited(s.dropLimit, s.tracked(agentLane(s.dropPost))))
	mux.HandleFunc("PUT /u/{token}/{name...}", s.limited(s.dropLimit, s.tracked(agentLane(s.dropPut))))
	mux.HandleFunc("OPTIONS /u/{token}", s.dropPreflight)
	mux.HandleFunc("OPTIONS /u/{token}/{name...}", s.dropPreflight)
	return s.guard(mux)
}

// cors 处理跨域请求；预检请求（OPTIONS）不带认证头，必须在 auth 之前直接放行。
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := origin != "" && (slices.Contains(s.corsOrigins, "*") || slices.Contains(s.corsOrigins, origin))
		if allowed {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Expose-Headers", "Content-Disposition, Content-Length, Content-Range, Mcp-Session-Id")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if allowed {
				h := w.Header()
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
				h.Set("Access-Control-Allow-Headers", "Authorization, X-Xiaoju-Token, X-Xiaoju-Session, X-Xiaoju-Agent, X-Share-Key, Content-Type, Range, If-Match, Idempotency-Key, Mcp-Session-Id, Mcp-Protocol-Version")
				h.Set("Access-Control-Max-Age", "86400")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type createFolderReq struct {
	ParentID *uuid.UUID `json:"parent_id"`
	Name     string     `json:"name"`
}

func (s *Server) createFolder(w http.ResponseWriter, r *http.Request) {
	var req createFolderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := validName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := s.svc.Store().CreateFolder(r.Context(), s.userID, req.ParentID, req.Name)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, f)
}

// GET /api/folders/root/children 列出根目录。
func (s *Server) listChildren(w http.ResponseWriter, r *http.Request) {
	var parent *uuid.UUID
	if id := r.PathValue("id"); id != "root" {
		u, err := uuid.Parse(id)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid folder id")
			return
		}
		parent = &u
	}
	items, err := s.svc.Store().ListChildren(r.Context(), s.userID, parent)
	if err != nil {
		s.fail(w, err)
		return
	}
	sortChildren(items, r.URL.Query().Get("sort"))
	// 分批取（?limit=&offset=）：相册上万张照片时 App 先拿最新的一批显示，边显示边取下一批；
	// 不带 limit 时照旧一次全给（老版本 App、网页）。还有下一批时回 next（下一批的 offset）。
	resp := map[string]any{}
	if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && limit > 0 {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		offset = max(0, min(offset, len(items)))
		end := min(offset+min(limit, 2000), len(items))
		resp["total"] = len(items)
		if end < len(items) {
			resp["next"] = end
		}
		items = items[offset:end]
	}
	out, err := s.withThumbs(r.Context(), items)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.withCounts(r.Context(), out); err != nil {
		s.fail(w, err)
		return
	}
	if resp["total"] != nil {
		if err := s.withPlaces(r.Context(), out); err != nil {
			s.fail(w, err)
			return
		}
	}
	resp["items"] = out
	writeJSONGzip(w, r, http.StatusOK, resp)
}

// withCounts 给列出的文件夹附上里面有几张照片、几个视频，和封面（最新一张的缩略图，网页做相册卡片）。
func (s *Server) withCounts(ctx context.Context, items []listItem) error {
	var ids []uuid.UUID
	for _, it := range items {
		if it.Type == meta.TypeFolder {
			ids = append(ids, it.ID)
		}
	}
	counts, err := s.svc.Store().CountInFolders(ctx, s.userID, ids)
	if err != nil {
		return err
	}
	for i := range items {
		if items[i].Type != meta.TypeFolder {
			continue
		}
		c := counts[items[i].ID]
		items[i].Counts = &c
		if c.Cover != nil && s.svc.CanThumbnail(&meta.File{ID: *c.Cover, Type: meta.TypeFile, Mime: c.CoverMime}) {
			items[i].Cover = s.thumbURL(*c.Cover)
		}
	}
	return nil
}

// POST /api/files?name=xxx[&parent_id=uuid][&dedupe=1]，请求体是文件原始内容（流式，不走 multipart）。
// dedupe=1 时网盘里已经有内容完全相同的文件就不再存，返回 200 {"same_content": true, "file": 那个文件}。
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	if err := validName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var parent *uuid.UUID
	if p := q.Get("parent_id"); p != "" {
		u, err := uuid.Parse(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid parent_id")
			return
		}
		parent = &u
	}
	ct := r.Header.Get("Content-Type")
	switch ct {
	case "", "application/octet-stream", "application/x-www-form-urlencoded": // curl -d 默认值，不可信
		ct = "application/octet-stream"
		if guess := mime.TypeByExtension(filepath.Ext(name)); guess != "" {
			ct = guess
		}
	}
	f, err := s.svc.Upload(r.Context(), service.UploadRequest{
		UserID: s.userID, ParentID: parent, Name: name, Mime: ct, Body: r.Body,
		SkipSameContent: q.Get("dedupe") == "1",
	})
	var same *service.SameContentError
	if errors.As(err, &same) {
		writeJSON(w, http.StatusOK, map[string]any{"same_content": true, "file": same.File})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, f)
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	f, err := s.svc.Store().Get(r.Context(), s.userID, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

// 下载支持 Range（断点续传、视频拖动），由 http.ServeContent 处理。
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	// 视频播放会发很多个 Range 请求：只有从头开始的那个算“看了一张”
	if rg := r.Header.Get("Range"); rg == "" || strings.HasPrefix(rg, "bytes=0-") {
		f, err := s.svc.Store().Get(r.Context(), s.userID, id)
		if err != nil {
			s.fail(w, err)
			return
		}
		if f.Type == meta.TypeFile && !s.mediaGate(w, r, f) {
			return
		}
	}
	s.serveContent(w, r, id)
}

// mediaGate：开启了格子口令时，照片、视频（预览和下载都算）每个会话每看随机 3–7 张，
// 下一张之前要先答对一道格子题（POST /api/auth/grid/challenge、/verify）。
func (s *Server) mediaGate(w http.ResponseWriter, r *http.Request, f *meta.File) bool {
	if !s.gridRequired() || !(strings.HasPrefix(f.Mime, "image/") || strings.HasPrefix(f.Mime, "video/")) {
		return true
	}
	sid, ok := s.sessionID(r)
	if !ok { // 开启格子口令后文件接口必须带会话（requireSession），这里只是兜底
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if s.views.Allow(sid) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "grid passcode check required", "code": "grid_required"})
	return false
}

// POST /api/files/{id}/link 生成限时有效的下载链接 /dl/{id}?exp=..&sig=..（相对路径），
// 加 &inline=1 可在浏览器内预览。
func (s *Server) createLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	f, err := s.svc.Store().Get(r.Context(), s.userID, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if f.Type != meta.TypeFile || f.TrashedAt != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	// prefetch=1：看大图时提前取旁边几张。开了格子口令时不给（提前取的不该算“看了几张”，也不能用来绕过抽查）
	if r.URL.Query().Get("prefetch") == "1" && s.gridRequired() &&
		(strings.HasPrefix(f.Mime, "image/") || strings.HasPrefix(f.Mime, "video/")) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "prefetch is off while the grid passcode is on", "code": "no_prefetch"})
		return
	}
	if !s.mediaGate(w, r, f) {
		return
	}
	exp := time.Now().Add(downloadLinkTTL).Unix()
	sig := s.linkSig(id, exp)
	link := map[string]any{
		"url":        fmt.Sprintf("/dl/%s?exp=%d&sig=%s", id, exp, sig),
		"expires_at": time.Unix(exp, 0).UTC(),
	}
	// 视频、照片另给一个走中转的原文件地址（机房直接从 Telegram 取，不受家里电脑上传带宽限制）
	if st := s.streamLink(f, fmt.Sprintf("exp=%d&sig=%s", exp, sig)); st != "" {
		link["stream"] = st
	}
	// 照片、视频另给一个大图预览的地址（最长边 1600 的 JPEG）：照片先显示它，放大看细节时再换原图；视频开始播放前先铺满显示它
	if s.svc.CanPreview(f) {
		link["preview"] = s.previewLink(f, fmt.Sprintf("exp=%d&sig=%s", exp, sig))
	}
	writeJSON(w, http.StatusOK, link)
}

// GET /pv/{id}?exp=..&sig=..：大图预览（签名和下载链接一样，createLink 给出）。做不了的返回 404，网页改用原图。
func (s *Server) signedPreview(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp ||
		!hmac.Equal([]byte(q.Get("sig")), []byte(s.linkSig(id, exp))) {
		writeError(w, http.StatusForbidden, "invalid or expired link")
		return
	}
	b, err := s.svc.Preview(r.Context(), s.userID, id)
	if errors.Is(err, service.ErrNoThumbnail) {
		writeError(w, http.StatusNotFound, "no preview for this file")
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", fmt.Sprintf("private, max-age=%d, immutable", max(0, exp-time.Now().Unix())))
	w.Write(b)
}

// GET /dl/{id}?exp=..&sig=..[&inline=1][&via=ai]（via=ai：AI agent 要的链接，走 AI 专用的 Bot）
func (s *Server) signedDownload(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Has("agent") { // AI 令牌给的永久链接：令牌还有效就能用
		if !s.agentLinkValid(r.Context(), id, q.Get("agent"), q.Get("sig")) {
			writeError(w, http.StatusForbidden, "invalid link, or the agent token behind it was revoked")
			return
		}
		s.serveContent(w, r.WithContext(storage.WithLane(r.Context(), storage.LaneAgent)), id)
		return
	}
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp ||
		!hmac.Equal([]byte(q.Get("sig")), []byte(s.linkSig(id, exp))) {
		writeError(w, http.StatusForbidden, "invalid or expired link")
		return
	}
	if q.Get("via") == "ai" {
		r = r.WithContext(storage.WithLane(r.Context(), storage.LaneAgent))
	}
	s.serveContent(w, r, id)
}

// linkSig 用管理员令牌签名，令牌更换后旧链接全部失效。
func (s *Server) linkSig(id uuid.UUID, exp int64) string {
	m := hmac.New(sha256.New, []byte("xiaoju download link\x00"+s.token))
	fmt.Fprintf(m, "%s\n%d", id, exp)
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Server) serveContent(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	f, rd, err := s.svc.Open(r.Context(), s.userID, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer rd.Close()
	if f.Mime != "" {
		w.Header().Set("Content-Type", f.Mime)
	}
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": f.Name}))
	http.ServeContent(w, r, f.Name, f.UpdatedAt, rd)
}

// DELETE /api/files/{id} 移入回收站；?permanent=1 永久删除（同时删除 Telegram 消息，仅限文件）。
func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var err error
	if permanent, _ := strconv.ParseBool(r.URL.Query().Get("permanent")); permanent {
		err = s.svc.Purge(r.Context(), s.userID, id)
	} else {
		err = s.svc.Store().Trash(r.Context(), s.userID, id)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/backup/status 返回双备份是否启用，以及已备份的分块数和字节数。
func (s *Server) backupStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.svc.BackupStatus(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// GET /api/stats[?folder=uuid] 返回整个网盘（或一个文件夹里，连同子文件夹）的统计：文件数（照片、视频、其他）、
// 总大小、已完整备份的文件数。
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	var folder *uuid.UUID
	if id := r.URL.Query().Get("folder"); id != "" {
		u, err := uuid.Parse(id)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid folder id")
			return
		}
		folder = &u
	}
	st, err := s.svc.Store().FolderStats(r.Context(), s.userID, folder)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// POST /api/backup/db 马上备份一次数据库（在后台做，进度看 /api/backup/status 的 db 字段）。
func (s *Server) startDBBackup(w http.ResponseWriter, r *http.Request) {
	switch err := s.svc.StartDBBackup(); {
	case errors.Is(err, service.ErrDBBackupRunning):
		writeError(w, http.StatusConflict, err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
	}
}

func (s *Server) reconcile(apply bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rep, err := s.svc.Reconcile(r.Context(), apply)
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rep)
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, meta.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, meta.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrFolderPurge), errors.Is(err, meta.ErrNotFolder), errors.Is(err, meta.ErrMoveIntoSelf),
		errors.Is(err, service.ErrEmptyUpload), errors.Is(err, service.ErrBodyTooLong):
		writeError(w, http.StatusBadRequest, err.Error())
	case clientGone(err):
		// 客户端已经走了：不算服务端出错，guard 每分钟按接口汇总（见 overload.go）
		writeError(w, http.StatusInternalServerError, "request canceled")
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return uuid.Nil, false
	}
	return id, true
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") || len(name) > 255 {
		return errors.New("invalid name")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
