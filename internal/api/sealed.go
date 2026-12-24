package api

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/langhua98/xiaoju-cloud/internal/media"
	"github.com/langhua98/xiaoju-cloud/internal/meta"
	"github.com/langhua98/xiaoju-cloud/internal/relay"
	"github.com/langhua98/xiaoju-cloud/internal/service"
)

// 手机自己加密、经中转写进 Telegram 的上传（App 打开时、夜里充电时的备份）。流程见 internal/relay/upload.go。
// 要登录（App 的会话），不像 /api/ingest 那样谁都能传。家里电脑这边只经手几百字节：文件密钥、收据。
//
//	POST /api/sealed/start
//	  头部和 /api/ingest 一样：X-File-Name、X-Xiaoju-Album、X-Xiaoju-Album-Name、X-Taken-At
//	  请求体 {"size": 字节数, "sha256": 明文的十六进制, "key": 文件密钥（base64，32 字节）}
//	  → 传过的：{"result":"skipped"}
//	  → 否则：{"result":"upload","id","name","part_size","relay":"https://中转/ru/{id}","query":"size=..&sig=..","expires_at"}
//	    手机按 part_size 切块加密，PUT relay/{块号}?query[&offset=] 传密文，收齐每块拿到收据
//	  中转不在线、或者不收上传时回 503 {"code":"relay_unavailable"}，手机改走老路（/api/ingest）
//	POST /api/sealed/{id}/finish
//	  请求体 {"parts":[{"iv": base64, "receipt": 中转给的收据}]}（按块号排好）→ 201 {"result":"uploaded","file"}

// sealedTicketTTL：通行证几小时有效（没传完的记录 6 小时后由 CleanupStaleUploads 清掉）。
const sealedTicketTTL = 5 * time.Hour

func (s *Server) sealedRoutes(files func(string, http.HandlerFunc)) {
	files("POST /api/sealed/start", s.sealedStart)
	files("POST /api/sealed/{id}/finish", s.sealedFinish)
}

type sealedStartReq struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Key    string `json:"key"`
}

func (s *Server) sealedStart(w http.ResponseWriter, r *http.Request) {
	rs := s.videoRelay
	if rs == nil || !rs.ok.Load() || !rs.uploads.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "relay is not taking uploads", "code": "relay_unavailable"})
		return
	}
	var req sealedStartReq
	if !decodeBody(w, r, &req) {
		return
	}
	sum, err := hex.DecodeString(req.SHA256)
	key, kerr := base64.StdEncoding.DecodeString(req.Key)
	if err != nil || len(sum) != 32 || kerr != nil || len(key) != 32 || req.Size < 0 {
		writeError(w, http.StatusBadRequest, "need size, sha256 (hex) and key (base64, 32 bytes)")
		return
	}
	name, ok := ingestName(r, "")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file name (X-File-Name)", "code": "missing_name"})
		return
	}
	folder, ok := ingestAlbums[strings.ToLower(strings.TrimSpace(r.Header.Get("X-Xiaoju-Album")))]
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown album")
		return
	}
	album, err := s.albumFolder(r, folder)
	if err != nil {
		s.fail(w, err)
		return
	}
	sub, ok := ingestSubAlbum(r, folder)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad album name")
		return
	} else if sub != "" {
		if album, err = s.subAlbumFolder(r, album, sub); err != nil {
			s.fail(w, err)
			return
		}
	}
	ctx := r.Context()
	// 传过的（名字、大小一样）：跳过
	if req.Size > 0 {
		if f, err := s.uploadedBefore(ctx, album.ID, name, req.Size); err != nil {
			s.fail(w, err)
			return
		} else if f != nil {
			s.fillTakenAt(ctx, f, ingestTakenAt(r))
			writeJSON(w, http.StatusOK, map[string]any{"result": "skipped", "name": f.Name})
			return
		}
	}
	// 内容完全一样的已经有了（改过名之类）：不再存，记下手机上的名字（和 /api/ingest 一样，按手机相册传的子文件夹照样存）
	if sub == "" && req.Size > 0 {
		private, err := s.svc.Store().InPrivateFolder(ctx, s.userID, &album.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		found, err := s.svc.Store().SameContent(ctx, s.userID, [][]byte{sum}, private, &album.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		if same := found[req.SHA256]; same != nil {
			if err := s.svc.Store().RecordAlias(ctx, album.ID, name, same.Size, same.ID); err != nil {
				s.log.Warn("sealed: record alias", "name", name, "err", err)
			}
			writeJSON(w, http.StatusOK, map[string]any{"result": "skipped", "name": name, "same_content": true})
			return
		}
	}
	mimeType := media.ByExt(filepath.Ext(name))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var f *meta.File
	for i := 1; ; i++ {
		n := name
		if i > 1 {
			n = withCopySuffix(name, i)
		}
		f, err = s.svc.StartSealed(ctx, service.SealedStart{
			UserID: s.userID, ParentID: &album.ID, Name: n, Mime: mimeType, TakenAt: ingestTakenAt(r), DEK: key,
		})
		if errors.Is(err, meta.ErrConflict) && i < 100 {
			continue
		}
		break
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.sealedSums.Store(f.ID, sealedPending{size: req.Size, sum: sum})
	t := relay.UploadTicket{File: f.ID, Size: req.Size, PartSize: s.svc.PartSize(), Expires: time.Now().Add(sealedTicketTTL).Unix()}
	s.log.Info("sealed upload started", "folder", folder, "name", f.Name, "size", req.Size, "client", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{
		"result": "upload", "id": f.ID, "name": f.Name, "part_size": t.PartSize,
		"relay": rs.url + "/ru/" + f.ID.String(), "query": t.Query(s.token),
		"expires_at": time.Unix(t.Expires, 0).UTC(),
	})
}

// sealedPending：开始时手机报的大小和明文摘要，传完时用（家里电脑重启了就没了，手机得重新开始）。
type sealedPending struct {
	size int64
	sum  []byte
}

type sealedFinishReq struct {
	Parts []struct {
		IV      string        `json:"iv"`
		Receipt relay.Receipt `json:"receipt"`
	} `json:"parts"`
}

func (s *Server) sealedFinish(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req sealedFinishReq
	if !decodeBody(w, r, &req) {
		return
	}
	v, ok := s.sealedSums.Load(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown upload; start again", "code": "upload_gone"})
		return
	}
	pend := v.(sealedPending)
	parts := make([]service.SealedPart, len(req.Parts))
	for i, p := range req.Parts {
		rc := p.Receipt
		iv, err := base64.StdEncoding.DecodeString(p.IV)
		sum, serr := hex.DecodeString(rc.SHA256)
		if err != nil || serr != nil || rc.File != id || rc.Part != i || !rc.Valid(s.token) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("part %d: bad receipt or iv", i), "code": "bad_receipt"})
			return
		}
		parts[i] = service.SealedPart{No: i, IV: iv, Size: rc.Size, SHA256: sum, ChannelID: rc.ChannelID, MessageID: rc.MessageID}
	}
	f, err := s.svc.FinishSealed(r.Context(), s.userID, id, pend.size, pend.sum, parts)
	if errors.Is(err, service.ErrBadParts) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "bad_parts"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.sealedSums.Delete(id)
	s.log.Info("sealed upload finished", "name", f.Name, "size", f.Size, "parts", len(parts), "client", clientIP(r))
	writeJSON(w, http.StatusCreated, map[string]any{"result": "uploaded", "file": f, "name": f.Name})
}
