package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

// Serialize operations on the same journal. A one-use 202 hint is local to
// this client: restart, contention, status recovery or a stale hint costs a
// poll, not a weaker resume check. No session URL is retained in the hint.
type uploadSlot struct {
	sync.Mutex
	operation string
	offset    int64
	until     time.Time
}

func (c *Client) lockUpload(op string) *uploadSlot {
	slot := &c.uploads[strings.IndexByte("0123456789abcdef", op[0])]
	slot.Lock()
	return slot
}

type uploadState struct {
	OperationID     string             `json:"operationId"`
	Pin             provider.UploadPin `json:"pin"`
	Phase           string             `json:"phase"` // creating | active | pending | verifying | committed
	Session         string             `json:"session,omitempty"`
	Expires         time.Time          `json:"expires,omitempty"`
	Offset          int64              `json:"offset"`
	PendingEnd      int64              `json:"pendingEnd,omitempty"`
	Hash            []byte             `json:"hash,omitempty"`        // acknowledged Offset
	PendingHash     []byte             `json:"pendingHash,omitempty"` // speculative PendingEnd
	AlbumParentID   string             `json:"albumParentId,omitempty"`
	PlaceholderID   string             `json:"placeholderId,omitempty"`
	PlaceholderETag string             `json:"placeholderETag,omitempty"`
	PlaceholderCTag string             `json:"placeholderCTag,omitempty"`
	Receipt         *provider.Item     `json:"receipt,omitempty"`
}

func (c *Client) uploadStatePath(opID string) string {
	return filepath.Join(c.stateDir, "gallery-upload-"+opID+".state")
}

func (c *Client) loadUploadState(opID string) (*uploadState, *provider.Error) {
	raw, err := config.ReadPrivateFile(c.uploadStatePath(opID), 64<<10)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fail(500, "journal", "state_unreadable")
	}
	var s uploadState
	if err := json.Unmarshal(raw, &s); err != nil || s.OperationID != opID {
		return nil, fail(500, "journal", "state_corrupt")
	}
	// Legacy pending records only saved the speculative hash. They can
	// advance, but cannot resume at a nonzero start without its checkpoint.
	if s.Phase == "pending" && s.PendingEnd < s.Pin.Size && s.PendingHash == nil {
		s.PendingHash, s.Hash = s.Hash, nil
	}
	return &s, nil
}

func (c *Client) saveUploadState(s *uploadState) *provider.Error {
	raw, err := json.Marshal(s)
	if err != nil {
		return fail(500, "journal", "state_encode")
	}
	if err := config.WritePrivateFile(c.uploadStatePath(s.OperationID), raw); err != nil {
		return fail(500, "journal", "state_write")
	}
	return nil
}

func (c *Client) validUploadPin(p provider.UploadPin) bool {
	if _, err := cleanRelPath(p.TargetPath); err != nil {
		return false
	}
	return validID(p.DriveID) && validID(p.TargetParentID) && validSegment(p.Name) &&
		strings.HasPrefix(p.TargetPath, c.appRoot+"/gallery/albums/") &&
		p.Size > maxPutBytes && p.Size < 1<<53 && hex40Re.MatchString(p.SHA1)
}

func (c *Client) UploadBegin(ctx context.Context, opID string, pin provider.UploadPin) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	if !hex64Re.MatchString(opID) || !c.validUploadPin(pin) {
		return none, fail(400, "input", "invalid_request")
	}
	slot := c.lockUpload(opID)
	defer slot.Unlock()
	slot.operation = ""
	existing, e := c.loadUploadState(opID)
	if e != nil {
		return none, e
	}
	if existing != nil {
		return none, fail(409, "journal", "operation_exists")
	}
	s := &uploadState{OperationID: opID, Pin: pin, Phase: "creating"}
	if e := c.ownPlaceholder(ctx, s); e != nil {
		return none, e
	}
	if e := c.saveUploadState(s); e != nil {
		return none, e
	}
	// Verified OneDrive Personal rule (R41): omit item.name, send conflictBehavior=fail only.
	u := c.driveBase() + "/items/" + url.PathEscape(pin.TargetParentID) + ":/" + url.PathEscape(pin.Name) + ":/createUploadSession"
	body := map[string]any{"item": map[string]string{conflictBehavior: "fail"}}
	var raw json.RawMessage
	if ce := c.graphCall(ctx, "create_session", http.MethodPost, u, body, map[string]string{"If-None-Match": "*"}, http.StatusOK, &raw); ce != nil {
		return none, ce
	}
	var sess struct {
		UploadURL          string    `json:"uploadUrl"`
		ExpirationDateTime time.Time `json:"expirationDateTime"`
		NextExpectedRanges []string  `json:"nextExpectedRanges"`
	}
	if err := json.Unmarshal(raw, &sess); err != nil || !c.trustedUploadURL(sess.UploadURL) || !time.Now().Before(sess.ExpirationDateTime) {
		return none, fail(502, "session", "invalid_session")
	}
	s.Session = sess.UploadURL
	s.Expires = sess.ExpirationDateTime
	if len(sess.NextExpectedRanges) > 0 {
		if ae := c.ackRanges(s, sess.NextExpectedRanges, sess.ExpirationDateTime, 0); ae != nil {
			return none, ae
		}
	} else if pe := c.pollSession(ctx, s, 0); pe != nil {
		return none, pe
	}
	if pe := c.recordPlaceholder(ctx, s); pe != nil {
		return none, pe
	}
	if se := c.saveUploadState(s); se != nil {
		return none, se
	}
	return c.replyOf(s), nil
}

func (c *Client) UploadChunk(ctx context.Context, opID string, start, total int64, data []byte) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	n := int64(len(data))
	if !hex64Re.MatchString(opID) || total <= maxPutBytes || start < 0 || start%chunkAlignment != 0 || n <= 0 || n > maxChunkSize || n > total-start || (n != total-start && n%chunkAlignment != 0) {
		return none, fail(400, "input", "invalid_request")
	}
	slot := c.lockUpload(opID)
	defer slot.Unlock()
	s, e := c.loadUploadState(opID)
	if e != nil {
		return none, e
	}
	if s == nil {
		return none, fail(410, "journal", "unknown_operation")
	}
	if s.Phase != "active" || start != s.Offset || total != s.Pin.Size {
		return none, fail(409, "session", "range_conflict")
	}
	end := start + n
	final := end == s.Pin.Size
	h := sha1.New()
	if start != 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(s.Hash); err != nil {
			return none, fail(500, "journal", "hash_corrupt")
		}
	}
	_, _ = h.Write(data)
	if final && hex.EncodeToString(h.Sum(nil)) != s.Pin.SHA1 {
		return none, fail(412, "input", "digest_mismatch")
	}
	recentAck := slot.operation == opID && slot.offset == start && time.Now().Before(slot.until) && time.Now().Before(s.Expires)
	slot.operation = ""
	if !recentAck {
		if pe := c.pollSession(ctx, s, start); pe != nil {
			return none, pe
		}
	}
	if pe := c.ownPlaceholder(ctx, s); pe != nil {
		return none, pe
	}
	want := http.StatusAccepted
	if final {
		want = http.StatusCreated // 200 could silently overwrite an existing file
	} else {
		var err error
		s.PendingHash, err = h.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return none, fail(500, "journal", "hash_marshal")
		}
	}
	s.Phase = "pending"
	s.PendingEnd = end
	if se := c.saveUploadState(s); se != nil {
		return none, se
	}
	raw, ce := c.sessionCall(ctx, s, http.MethodPut, data, fmtRange(start, end-1, total), want)
	if ce != nil {
		return none, ce
	}
	if !final {
		var ack struct {
			ExpirationDateTime time.Time `json:"expirationDateTime"`
			NextExpectedRanges []string  `json:"nextExpectedRanges"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			return none, fail(502, "session", "invalid_ack")
		}
		if ae := c.ackRanges(s, ack.NextExpectedRanges, ack.ExpirationDateTime, end); ae != nil {
			return none, ae
		}
		if se := c.saveUploadState(s); se != nil {
			return none, se
		}
		slot.operation, slot.offset, slot.until = opID, end, time.Now().Add(time.Minute)
		return c.replyOf(s), nil
	}
	var g graphItem
	if err := json.Unmarshal(raw, &g); err != nil {
		return none, fail(412, "response", "invalid_commit")
	}
	// Personal may return only the identity and content version. Journal them
	// before the independent metadata and byte checks so status can resume.
	if !validID(g.ID) || !strongTag(g.CTag) || g.Remote != nil || g.Deleted != nil || g.Folder != nil ||
		(s.PlaceholderID != "" && g.ID != s.PlaceholderID) ||
		(s.PlaceholderCTag != "" && g.CTag == s.PlaceholderCTag) {
		return none, fail(412, "response", "creation_unverified")
	}
	s.Receipt = &provider.Item{ItemID: g.ID, CTag: g.CTag}
	s.Phase = "verifying"
	s.Offset = end
	s.Hash = nil
	s.PendingEnd = 0
	s.Session = ""
	if se := c.saveUploadState(s); se != nil {
		return none, se
	}
	if ve := c.verifyUploaded(ctx, s); ve != nil {
		return none, ve
	}
	if se := c.saveUploadState(s); se != nil {
		return none, se
	}
	return c.replyOf(s), nil
}

type verifyJob struct {
	done  chan struct{}
	reply provider.UploadSessionReply
	err   *provider.Error
}

func cloneUploadState(s *uploadState) uploadState {
	work := *s
	if s.Receipt != nil {
		r := *s.Receipt
		work.Receipt = &r
	}
	return work
}

// runVerify deduplicates and detaches full-file readback verification for an
// already-finalized upload so a caller's shorter HTTP timeout does not discard
// progress and force an infinite restart loop. Callers must NOT hold slot.
func (c *Client) runVerify(ctx context.Context, opID string, s *uploadState) (provider.UploadSessionReply, *provider.Error) {
	c.verifyingMu.Lock()
	if c.verifying == nil {
		c.verifying = make(map[string]*verifyJob)
	}
	job := c.verifying[opID]
	if job == nil {
		job = &verifyJob{done: make(chan struct{})}
		c.verifying[opID] = job
		work := cloneUploadState(s)
		vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
		go func() {
			defer cancel()
			ve := c.verifyUploaded(vctx, &work)
			if ve == nil {
				slot := c.lockUpload(opID)
				cur, le := c.loadUploadState(opID)
				if le != nil {
					ve = le
				} else if cur == nil {
					ve = fail(410, "journal", "unknown_operation")
				} else if cur.Phase == "verifying" || cur.Phase == "committed" {
					if se := c.saveUploadState(&work); se != nil {
						ve = se
					}
				}
				slot.Unlock()
			}
			if ve == nil {
				job.reply = c.replyOf(&work)
			} else {
				job.err = ve
			}
			c.verifyingMu.Lock()
			delete(c.verifying, opID)
			c.verifyingMu.Unlock()
			close(job.done)
		}()
	}
	c.verifyingMu.Unlock()
	select {
	case <-job.done:
		return job.reply, job.err
	case <-ctx.Done():
		return provider.UploadSessionReply{}, fail(503, "readback", "verifying_in_progress")
	}
}

func (c *Client) UploadStatus(ctx context.Context, opID string) (provider.UploadSessionReply, *provider.Error) {
	var none provider.UploadSessionReply
	if !hex64Re.MatchString(opID) {
		return none, fail(400, "input", "invalid_request")
	}
	slot := c.lockUpload(opID)
	s, e := c.loadUploadState(opID)
	if e != nil {
		slot.Unlock()
		return none, e
	}
	if s == nil {
		slot.Unlock()
		return none, fail(410, "journal", "unknown_operation")
	}
	slot.operation = ""
	switch {
	case s.Phase == "committed" && s.Receipt != nil && s.Receipt.SHA1 == s.Pin.SHA1 &&
		(s.Receipt.SHA1Source == "content_readback" || s.Receipt.SHA1Source == "content"):
		after, ae := c.StatByID(ctx, s.Receipt.ItemID)
		if ae != nil {
			slot.Unlock()
			return none, ae
		}
		if !s.matchesReceipt(after) {
			slot.Unlock()
			return none, fail(412, "readback", "version_changed")
		}
		after.SHA1 = s.Receipt.SHA1
		after.SHA1Source = s.Receipt.SHA1Source
		after.Path = s.Pin.TargetPath + "/" + s.Pin.Name
		s.Receipt = &after
	case s.Phase == "verifying" || s.Phase == "committed":
		work := cloneUploadState(s)
		slot.Unlock()
		return c.runVerify(ctx, opID, &work)
	case s.Phase == "active":
		if pe := c.pollSession(ctx, s, s.Offset); pe != nil {
			slot.Unlock()
			return none, pe
		}
	case s.Phase == "pending" && s.Offset < s.PendingEnd && s.PendingEnd <= s.Pin.Size:
		if pe := c.pollSession(ctx, s, s.PendingEnd); pe != nil {
			slot.Unlock()
			return none, pe
		}
	default:
		slot.Unlock()
		return none, fail(409, "session", "outcome_unknown")
	}
	if se := c.saveUploadState(s); se != nil {
		slot.Unlock()
		return none, se
	}
	reply := c.replyOf(s)
	slot.Unlock()
	return reply, nil
}

func (c *Client) replyOf(s *uploadState) provider.UploadSessionReply {
	r := provider.UploadSessionReply{
		OK:          true,
		OperationID: s.OperationID,
		State:       s.Phase,
		Settled:     true,
		Receipt:     s.Receipt,
	}
	if s.Phase == "active" {
		r.NextExpectedRanges = []string{strconv.FormatInt(s.Offset, 10) + "-"}
	}
	return r
}

func (c *Client) ackRanges(s *uploadState, ranges []string, exp time.Time, next int64) *provider.Error {
	start := strconv.FormatInt(next, 10)
	end := strconv.FormatInt(s.Pin.Size-1, 10)
	if len(ranges) != 1 || next < 0 || next >= s.Pin.Size || next%chunkAlignment != 0 ||
		(ranges[0] != start+"-" && ranges[0] != start+"-"+end) || !time.Now().Before(exp) {
		return fail(409, "session", "unsettled_range")
	}
	if s.Phase == "pending" && next == s.PendingEnd {
		if len(s.PendingHash) == 0 {
			return fail(500, "journal", "hash_corrupt")
		}
		s.Hash = s.PendingHash
	}
	s.PendingHash = nil
	s.Phase = "active"
	s.Offset = next
	s.PendingEnd = 0
	s.Expires = exp
	return nil
}

func (c *Client) pollSession(ctx context.Context, s *uploadState, next int64) *provider.Error {
	raw, e := c.sessionCall(ctx, s, http.MethodGet, nil, "", http.StatusOK)
	if e != nil {
		return e
	}
	var ack struct {
		ExpirationDateTime time.Time `json:"expirationDateTime"`
		NextExpectedRanges []string  `json:"nextExpectedRanges"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return fail(502, "session", "invalid_ack")
	}
	// Only a status poll may settle a pending PUT at its original start.
	// A final PUT still needs a receipt to commit (ackRanges excludes EOF).
	if s.Phase == "pending" && (s.Offset == 0 || len(s.Hash) != 0) {
		if c.ackRanges(s, ack.NextExpectedRanges, ack.ExpirationDateTime, s.Offset) == nil {
			return nil
		}
	}
	return c.ackRanges(s, ack.NextExpectedRanges, ack.ExpirationDateTime, next)
}

func (c *Client) sessionCall(ctx context.Context, s *uploadState, method string, body []byte, contentRange string, want int) (json.RawMessage, *provider.Error) {
	if !c.trustedUploadURL(s.Session) || !time.Now().Before(s.Expires) {
		return nil, fail(410, "session", "session_unavailable")
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Session, r)
	if err != nil {
		return nil, fail(502, "session", "bad_session_url")
	}
	req.Header.Set("Cache-Control", "no-store")
	if body != nil {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", contentRange)
	}
	resp, err := c.rawHTTP.Do(req)
	if err != nil {
		return nil, fail(502, "session", "session_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		if resp.StatusCode == 404 || resp.StatusCode == 410 {
			return nil, fail(410, "session", "session_unavailable")
		}
		return nil, mapStatusError("session", resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || len(raw) >= 64<<10 || !json.Valid(raw) {
		return nil, fail(502, "session", "invalid_response")
	}
	return raw, nil
}

func (c *Client) lookupChild(ctx context.Context, driveID, parentID, name string) (*provider.Item, *provider.Error) {
	u := c.driveBase() + "/items/" + url.PathEscape(parentID) + ":/" + url.PathEscape(name) + "?$select=" + url.QueryEscape(graphSelect)
	var g graphItem
	if e := c.graphCall(ctx, "vacancy", http.MethodGet, u, nil, nil, http.StatusOK, &g); e != nil {
		if e.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, e
	}
	if !strings.EqualFold(g.Name, name) {
		return nil, fail(409, "vacancy", "target_occupied")
	}
	it, ie := g.toItem("")
	if ie != nil {
		return nil, ie
	}
	if it.ParentID != parentID || (driveID != "" && it.DriveID != driveID) {
		return nil, fail(409, "vacancy", "target_occupied")
	}
	return &it, nil
}

func (c *Client) recordPlaceholder(ctx context.Context, s *uploadState) *provider.Error {
	sib, e := c.lookupChild(ctx, s.Pin.DriveID, s.Pin.TargetParentID, s.Pin.Name)
	if e != nil || sib == nil {
		return e
	}
	if sib.IsFolder {
		return fail(409, "vacancy", "target_occupied")
	}
	st, se := c.StatByID(ctx, sib.ItemID)
	if se != nil {
		return se
	}
	if st.IsFolder || st.ItemID != sib.ItemID || st.DriveID != s.Pin.DriveID || st.ParentID != s.Pin.TargetParentID || st.Name != s.Pin.Name || st.Size != 0 || !strongTag(st.ETag) || !strongTag(st.CTag) {
		return fail(409, "vacancy", "target_occupied")
	}
	s.PlaceholderID = st.ItemID
	s.PlaceholderETag = st.ETag
	s.PlaceholderCTag = st.CTag
	return nil
}

func (c *Client) ownPlaceholder(ctx context.Context, s *uploadState) *provider.Error {
	album, e := c.StatByID(ctx, s.Pin.TargetParentID)
	if e != nil {
		return e
	}
	if !album.IsFolder || album.ItemID != s.Pin.TargetParentID || album.DriveID != s.Pin.DriveID ||
		album.Path != s.Pin.TargetPath || !validID(album.ParentID) ||
		(s.AlbumParentID != "" && album.ParentID != s.AlbumParentID) {
		return fail(412, "album", "binding_mismatch")
	}
	s.AlbumParentID = album.ParentID
	sib, e := c.lookupChild(ctx, s.Pin.DriveID, s.Pin.TargetParentID, s.Pin.Name)
	if e != nil {
		return e
	}
	if sib == nil {
		if s.PlaceholderID != "" {
			return fail(409, "vacancy", "placeholder_missing")
		}
		return nil
	}
	if s.PlaceholderID == "" || sib.IsFolder || sib.ItemID != s.PlaceholderID {
		return fail(409, "vacancy", "target_occupied")
	}
	st, se := c.StatByID(ctx, sib.ItemID)
	if se != nil {
		return se
	}
	if st.IsFolder || st.ItemID != s.PlaceholderID || st.ParentID != album.ItemID ||
		st.Name != s.Pin.Name || st.DriveID != s.Pin.DriveID || st.Size != 0 || st.ETag != s.PlaceholderETag || st.CTag != s.PlaceholderCTag {
		return fail(409, "vacancy", "target_occupied")
	}
	return nil
}

func (s *uploadState) matchesReceipt(it provider.Item) bool {
	return !it.IsFolder && it.ItemID == s.Receipt.ItemID && it.CTag == s.Receipt.CTag &&
		strongTag(it.ETag) && it.Size == s.Pin.Size && it.DriveID == s.Pin.DriveID &&
		it.ParentID == s.Pin.TargetParentID && it.Name == s.Pin.Name &&
		(it.SHA1 == "" || it.SHA1 == s.Pin.SHA1)
}

func (c *Client) verifyUploaded(ctx context.Context, s *uploadState) *provider.Error {
	if s.Receipt == nil || !validID(s.Receipt.ItemID) || !strongTag(s.Receipt.CTag) {
		return fail(500, "journal", "missing_receipt")
	}
	before, e := c.StatByID(ctx, s.Receipt.ItemID)
	if e != nil {
		log.Printf("onedrive verifyUploaded stage=stat_before status=%d code=%s", e.Status, e.Code)
		return e
	}
	if !s.matchesReceipt(before) {
		log.Printf("onedrive verifyUploaded stage=mismatch_before size_eq=%v sha1_present=%v etag_ok=%v ctag_eq=%v",
			before.Size == s.Pin.Size, before.SHA1 != "", strongTag(before.ETag), before.CTag == s.Receipt.CTag)
		return fail(412, "readback", "version_changed")
	}
	rc, status, headers, ce := c.OpenContent(ctx, before.ItemID, "")
	if ce != nil {
		log.Printf("onedrive verifyUploaded stage=open_content status=%d code=%s", ce.Status, ce.Code)
		return ce
	}
	if status != http.StatusOK || !matchesContentHeaders(headers, s.Pin.Size) {
		log.Printf("onedrive verifyUploaded stage=headers status=%d len_match=%v", status, matchesContentHeaders(headers, s.Pin.Size))
		_ = rc.Close()
		return fail(412, "readback", "content_unverified")
	}
	h := sha1.New()
	n, err := io.Copy(h, io.LimitReader(rc, s.Pin.Size+1))
	digest := hex.EncodeToString(h.Sum(nil))
	if rc.Close() != nil || err != nil || n != s.Pin.Size || digest != s.Pin.SHA1 || ctx.Err() != nil {
		log.Printf("onedrive verifyUploaded stage=copy n=%d want=%d err=%v digest_eq=%v ctx_err=%v",
			n, s.Pin.Size, err != nil, digest == s.Pin.SHA1, ctx.Err() != nil)
		return fail(412, "readback", "content_unverified")
	}
	after, ae := c.StatByID(ctx, before.ItemID)
	if ae != nil {
		log.Printf("onedrive verifyUploaded stage=stat_after status=%d code=%s", ae.Status, ae.Code)
		return ae
	}
	if !s.matchesReceipt(after) {
		log.Printf("onedrive verifyUploaded stage=mismatch_after")
		return fail(412, "readback", "version_changed")
	}
	after.SHA1 = digest
	after.SHA1Source = "content_readback"
	after.Path = s.Pin.TargetPath + "/" + s.Pin.Name
	s.Receipt = &after
	s.Phase = "committed"
	return nil
}
