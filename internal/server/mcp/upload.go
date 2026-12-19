package mcp

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/directdl"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/api"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/auth"
)

const (
	uploadLimit = 100 << 20
	uploadTTL   = 5 * time.Minute
)

// 只存解析后的目标和原令牌的哈希。上传端不需要知道 MCP 客户端的长期令牌。
type pendingUpload struct {
	ref                      *nagiv1.VolumeFileRef
	tokenHash, expected, sum string
	expires                  time.Time
}

type UploadFileArgs struct {
	FileArg
	UploadSHA256   string `json:"upload_sha256" jsonschema:"SHA-256 hex of the new file to upload (up to 100 MiB)"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty" jsonschema:"required to overwrite: SHA-256 of the existing file from read_file with encoding sha256"`
}

func toolUploadFile(c *call, in UploadFileArgs) (any, error) {
	ref, err := c.fileRef(in.FileArg)
	if err != nil {
		return nil, err
	}
	if len(ref.GetPath()) > 4096 || len(ref.GetVolume()) > 255 {
		return nil, errors.New("volume or path too long")
	}
	if !directdl.ValidSHA256(in.UploadSHA256) || in.ExpectedSHA256 != "" && !directdl.ValidSHA256(in.ExpectedSHA256) {
		return nil, errors.New("expected a 64-digit hexadecimal SHA-256")
	}
	if c.req == nil || c.req.Extra == nil || c.req.Extra.TokenInfo == nil {
		return nil, errors.New("binary upload requires an MCP access token")
	}
	extra := c.req.Extra.TokenInfo.Extra
	tokenHash, _ := extra["tokenHash"].(string)
	if tokenHash == "" {
		return nil, errors.New("binary upload requires an MCP access token")
	}
	ticket := auth.NewSecret()
	key := auth.HashToken(ticket)
	h := c.h
	h.uploads.Store(key, pendingUpload{ref, tokenHash, in.ExpectedSHA256, in.UploadSHA256, time.Now().Add(uploadTTL)})
	time.AfterFunc(uploadTTL, func() { h.uploads.Delete(key) })
	return map[string]any{"method": "PUT", "url": extra["endpoint"], "upload_token": ticket, "max_bytes": uploadLimit, "expires_in_seconds": int(uploadTTL.Seconds()),
		"next": "No file written yet. PUT the raw file to url with Authorization: Bearer <upload_token>. One use only; keep the token private. Check the HTTP response for success."}, nil
}

func (h *handler) upload(w http.ResponseWriter, r *http.Request) {
	secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	v, found := h.uploads.LoadAndDelete(auth.HashToken(secret))
	if !ok || !found || !time.Now().Before(v.(pendingUpload).expires) {
		http.Error(w, "invalid or expired upload token", http.StatusUnauthorized)
		return
	}
	p := v.(pendingUpload)
	u, _, err := h.o.Auth.RecheckToken(r.Context(), p.tokenHash, auth.RequestIP(r.RemoteAddr, r.Header))
	if err != nil {
		http.Error(w, "access token no longer valid", http.StatusUnauthorized)
		return
	}
	t := uploadFileTool
	if !t.allowedFor(u, h.o.Standby) {
		h.recordDenied(r.Context(), u, t.name, "file upload no longer allowed")
		http.Error(w, "file upload no longer allowed", http.StatusForbidden)
		return
	}
	start := time.Now()
	ctx := auth.WithInternalUser(r.Context(), u)
	cctx, col := audit.WithCollector(ctx)
	cctx, notes := api.WithFailureNotes(cctx)
	c := &call{ctx: cctx, u: u, h: h}
	ref := p.ref
	args, _ := json.Marshal(map[string]string{"project": ref.GetProjectId(), "container": ref.GetContainer(), "volume": ref.GetVolume(), "path": ref.GetPath(), "upload_sha256": p.sum, "expected_sha256": p.expected})
	var out any
	if r.ContentLength > uploadLimit {
		err = &http.MaxBytesError{Limit: uploadLimit}
	} else {
		out, err = c.writeFile(ref, http.MaxBytesReader(w, r.Body, uploadLimit), p.expected, p.sum)
	}
	if err != nil {
		h.record(ctx, u, t, args, audit.ResultFailed, notes.Mark(err), 0, time.Since(start), col)
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			http.Error(w, "file exceeds 100 MiB", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, toolError(err).Error(), http.StatusBadRequest)
		}
		return
	}
	b, _ := json.Marshal(out)
	h.record(ctx, u, t, args, audit.ResultOK, "", len(b), time.Since(start), col)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// 节点收到正常 EOF 才提交。因此在把 EOF 传给 mesh 之前核对内容，不能等写完才检查。
type uploadReader struct {
	src  io.Reader
	hash hash.Hash
	want string
	size int64
}

func (r *uploadReader) Read(b []byte) (int, error) {
	n, err := r.src.Read(b)
	r.size += int64(n)
	r.hash.Write(b[:n])
	if err == io.EOF && r.want != "" && !strings.EqualFold(hex.EncodeToString(r.hash.Sum(nil)), r.want) {
		return n, errors.New("file does not match upload_sha256")
	}
	return n, err
}
