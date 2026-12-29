package webdav

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

const stagingDirName = "webdav-staging"

type operationLock struct {
	mu   sync.Mutex
	refs int
}

// A waiter holds a reference even before it acquires the operation mutex.
func (c *Client) lockOperation(id string) func() {
	c.uploadMu.Lock()
	op := c.operations[id]
	if op == nil {
		op = &operationLock{}
		c.operations[id] = op
	}
	op.refs++
	c.uploadMu.Unlock()
	op.mu.Lock()
	return func() {
		op.mu.Unlock()
		c.uploadMu.Lock()
		op.refs--
		if op.refs == 0 {
			delete(c.operations, id)
		}
		c.uploadMu.Unlock()
	}
}

type uploadMeta struct {
	PutETag     string             `json:"putETag,omitempty"`
	OperationID string             `json:"operationId"`
	Pin         provider.UploadPin `json:"pin"`
	Phase       string             `json:"phase"` // "active" | "verifying" | "committed"
	Offset      int64              `json:"offset"`
	Receipt     *provider.Item     `json:"receipt,omitempty"`
}

func (c *Client) opDir(opID string) string {
	return filepath.Join(c.stateDir, stagingDirName, opID)
}

func (c *Client) opMetaPath(opID string) string {
	return filepath.Join(c.opDir(opID), "meta.json")
}

func (c *Client) opDataPath(opID string) string {
	return filepath.Join(c.opDir(opID), "data.part")
}

func (c *Client) loadUploadMeta(opID string) (*uploadMeta, *provider.Error) {
	raw, err := config.ReadPrivateFile(c.opMetaPath(opID), 64<<10)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fail(500, "journal", "state_unreadable")
	}
	var m uploadMeta
	if err := json.Unmarshal(raw, &m); err != nil || m.OperationID != opID {
		return nil, fail(500, "journal", "state_corrupt")
	}
	return &m, nil
}

func (c *Client) saveUploadMeta(m *uploadMeta) *provider.Error {
	raw, err := json.Marshal(m)
	if err != nil {
		return fail(500, "journal", "state_encode")
	}
	if err := config.WritePrivateFile(c.opMetaPath(m.OperationID), raw); err != nil {
		return fail(500, "journal", "state_write")
	}
	return nil
}

func (c *Client) UploadBegin(ctx context.Context, opID string, pin provider.UploadPin) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	if !hex64Re.MatchString(opID) {
		return none, fail(400, "input", "invalid_request")
	}
	if c.stateDir == "" {
		return none, fail(500, "journal", "state_dir_required")
	}
	wantSHA1 := strings.ToLower(pin.SHA1)
	if (pin.DriveID != "" && pin.DriveID != driveID) ||
		!validSegment(pin.Name) ||
		pin.Size <= 0 || pin.Size >= 1<<53 ||
		!hex40Re.MatchString(wantSHA1) {
		return none, fail(400, "input", "invalid_request")
	}
	parentRel, te := c.resolveTargetDir(pin.TargetParentID, pin.TargetPath)
	if te != nil {
		return none, te
	}
	// Verify destination folder exists and is a collection before staging bytes.
	parentItem, se := c.statRel(ctx, "album", parentRel, parentRel == "")
	if se != nil {
		return none, se
	}
	if !parentItem.IsFolder {
		return none, fail(409, "album", "target_not_folder")
	}

	defer c.lockOperation(opID)()

	existing, e := c.loadUploadMeta(opID)
	if e != nil {
		return none, e
	}
	if existing != nil {
		return none, fail(409, "journal", "operation_exists")
	}
	if err := os.MkdirAll(filepath.Join(c.stateDir, stagingDirName), 0o700); err != nil {
		return none, fail(500, "journal", "staging_mkdir")
	}
	if err := os.MkdirAll(c.opDir(opID), 0o700); err != nil {
		return none, fail(500, "journal", "staging_mkdir")
	}
	f, err := openStageFile(c.opDataPath(opID), true)
	if err != nil {
		return none, fail(500, "journal", "staging_open")
	}
	if err := f.Close(); err != nil {
		return none, fail(500, "journal", "staging_close")
	}
	pin.DriveID = driveID
	pin.TargetParentID = encodeItemID(parentRel)
	pin.TargetPath = parentRel
	pin.SHA1 = wantSHA1
	meta := &uploadMeta{
		OperationID: opID,
		Pin:         pin,
		Phase:       "active",
		Offset:      0,
	}
	if se := c.saveUploadMeta(meta); se != nil {
		return none, se
	}
	return replyOf(meta), nil
}

func (c *Client) UploadChunk(ctx context.Context, opID string, start, total int64, data []byte) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	n := int64(len(data))
	if !hex64Re.MatchString(opID) || total <= 0 || start < 0 || n <= 0 || n > total-start {
		return none, fail(400, "input", "invalid_request")
	}
	if c.stateDir == "" {
		return none, fail(500, "journal", "state_dir_required")
	}

	defer c.lockOperation(opID)()

	meta, e := c.loadUploadMeta(opID)
	if e != nil {
		return none, e
	}
	if meta == nil {
		return none, fail(410, "journal", "unknown_operation")
	}
	if meta.Phase == "verifying" && total == meta.Pin.Size && start+n == total {
		return c.verifyUpload(ctx, meta)
	}
	if meta.Phase != "active" || start != meta.Offset || total != meta.Pin.Size {
		return none, fail(409, "session", "range_conflict")
	}
	f, err := openStageFile(c.opDataPath(opID), false)
	if err != nil {
		return none, fail(500, "journal", "staging_open")
	}
	defer f.Close()

	// Truncate to the committed offset so a crashed prior write never leaves trailing bytes.
	if err := f.Truncate(start); err != nil {
		return none, fail(500, "journal", "staging_truncate")
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return none, fail(500, "journal", "staging_seek")
	}
	if _, err := f.Write(data); err != nil {
		return none, fail(500, "journal", "staging_write")
	}
	if err := f.Sync(); err != nil {
		return none, fail(500, "journal", "staging_sync")
	}

	next := start + n
	if next < total {
		meta.Offset = next
		if se := c.saveUploadMeta(meta); se != nil {
			return none, se
		}
		return replyOf(meta), nil
	}

	// Final chunk: stream staged file from disk to verify SHA-1 and PUT without loading into RAM.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return none, fail(500, "journal", "staging_seek")
	}
	h := sha1.New()
	copied, err := io.Copy(h, io.LimitReader(f, total+1))
	if err != nil || copied != total {
		return none, fail(500, "journal", "staging_read")
	}
	if hex.EncodeToString(h.Sum(nil)) != meta.Pin.SHA1 {
		return none, fail(412, "input", "digest_mismatch")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return none, fail(500, "journal", "staging_seek")
	}

	destRel := joinRel(meta.Pin.TargetPath, meta.Pin.Name)
	req, err := c.newRequest(ctx, http.MethodPut, c.itemURL(destRel, false), f)
	if err != nil {
		return none, fail(400, "put", "bad_request")
	}
	req.ContentLength = total
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("If-None-Match", "*")
	resp, de := c.do(c.uploadHTTP, "put", req)
	if de != nil {
		return none, de
	}
	putETag := strings.TrimSpace(resp.Header.Get("ETag"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return none, mapStatusError("put", resp)
	}

	// Persist the readback step before verification; retrying a status check
	// or final range never issues a second create-only PUT.
	meta.Phase = "verifying"
	meta.Offset = total
	meta.PutETag = putETag
	if se := c.saveUploadMeta(meta); se != nil {
		return none, se
	}
	return c.verifyUpload(ctx, meta)
}

func (c *Client) verifyUpload(ctx context.Context, meta *uploadMeta) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	destRel := joinRel(meta.Pin.TargetPath, meta.Pin.Name)
	total, putETag := meta.Pin.Size, meta.PutETag
	verified, ve := c.StatByID(ctx, encodeItemID(destRel))
	if ve != nil {
		return none, ve
	}
	if verified.IsFolder || verified.Size != total {
		return none, fail(412, "readback", "size_mismatch")
	}
	if verified.ETag != "" && !strongTag(verified.ETag) {
		return none, fail(412, "readback", "weak_etag")
	}
	if putETag != "" && strongTag(putETag) && verified.ETag != "" && verified.ETag != putETag {
		return none, fail(412, "readback", "version_changed")
	}
	if verified.SHA1 == "" {
		verified.SHA1 = meta.Pin.SHA1
		verified.SHA1Source = "input"
	}
	meta.Phase = "committed"
	meta.Offset = total
	meta.Receipt = &verified
	if se := c.saveUploadMeta(meta); se != nil {
		return none, se
	}
	_ = os.Remove(c.opDataPath(meta.OperationID))
	return replyOf(meta), nil
}

func (c *Client) UploadStatus(ctx context.Context, opID string) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	if !hex64Re.MatchString(opID) {
		return none, fail(400, "input", "invalid_request")
	}
	if c.stateDir == "" {
		return none, fail(500, "journal", "state_dir_required")
	}
	defer c.lockOperation(opID)()

	meta, e := c.loadUploadMeta(opID)
	if e != nil {
		return none, e
	}
	if meta == nil {
		return none, fail(410, "journal", "unknown_operation")
	}
	if meta.Phase == "verifying" {
		return c.verifyUpload(ctx, meta)
	}
	return replyOf(meta), nil
}

func replyOf(m *uploadMeta) provider.UploadSessionReply {
	r := provider.UploadSessionReply{
		OK:          true,
		OperationID: m.OperationID,
		State:       m.Phase,
		Settled:     true,
		Receipt:     m.Receipt,
	}
	if m.Phase == "active" {
		r.NextExpectedRanges = []string{strconv.FormatInt(m.Offset, 10) + "-"}
	}
	return r
}

func openStageFile(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, os.ErrInvalid
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
