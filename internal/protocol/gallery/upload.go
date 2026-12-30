package gallery

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"strings"
	"time"

	"github.com/huali/m2od/internal/config"
)

const bufferLimit = config.DefaultMaxFile
const pendingLimit = 8
const pendingTTL = 5 * time.Minute

type pendingUpload struct {
	token, id, res, md5 string
	q                   Query
	target              Target
	result              LookupResult
	resume              *streamResume
	draft               Row
	created             time.Time
	timer               *time.Timer
	receiving, ready    bool
	data                []byte
	stage               Stage
	cancelInput         func()
}

type UploadReceipt struct {
	UploadID   string `json:"uploadId"`
	SHA1       string `json:"sha1"`
	MD5        string `json:"md5"`
	Size       int64  `json:"size"`
	CommitMeta string `json:"commitMeta"`
}

func kssUpload(origin, token string) Row {
	link := origin + "/kss/upload/" + token
	return Row{"upload_id": token, "uploadId": token, "file_meta": token, "node_urls": []string{link}, "uploadUrl": link,
		"block_metas": []Row{{"is_existed": 0, "block_meta": token}}, "block_infos": []Row{{"is_complete": false}}}
}

func (s *Service) discard(token string) error {
	u := s.pending[token]
	if u == nil {
		return nil
	}
	delete(s.pending, token)
	u.timer.Stop()
	if u.cancelInput != nil {
		u.cancelInput()
	}
	u.data = nil
	s.publishView()
	if u.stage != nil {
		return u.stage.Cleanup()
	}
	return nil
}
func (s *Service) expire() {
	now := s.opt.Now()
	for token, u := range s.pending {
		if age := now.Sub(u.created); age < 0 || age >= pendingTTL {
			_ = s.discard(token)
		}
	}
}

// ExpireUploads also supports embedders with a manual clock. Each ticket
// independently arms a real timer, even when the gallery receives no traffic.
func (s *Service) ExpireUploads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
}

func (s *Service) enqueue(u *pendingUpload) error {
	if len(s.pending) >= pendingLimit || !validID(u.id) || s.active() != nil {
		return errPaused
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return errPaused
	}
	u.token = "upl_" + hex.EncodeToString(b[:])
	if s.pending[u.token] != nil {
		return errPaused
	}
	u.created = s.opt.Now()
	s.pending[u.token] = u
	u.timer = time.AfterFunc(pendingTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending[u.token] == u {
			_ = s.discard(u.token)
		}
	})
	s.publishView()
	return nil
}

func (s *Service) checkPending(u *pendingUpload) error {
	return s.checkPendingMode(u, true)
}

func (s *Service) checkPendingMode(u *pendingUpload, requireLease bool) error {
	if u == nil || s.pending[u.token] != u || s.state == nil {
		return errPaused
	}
	target, _, err := s.binding(u.q.AlbumID)
	if err != nil || target != u.target {
		return errPaused
	}
	if u.res != "" {
		r := s.visibleItem(u.id)
		if r["status"] != "custom" || text(r["groupId"]) != u.q.AlbumID {
			return errPaused
		}
		return nil
	}
	if s.state.Items[u.id] != nil {
		return errPaused
	}
	if !requireLease {
		return nil
	}
	key := ""
	if u.resume != nil {
		key = u.resume.key
	}
	if u.result.Lease == nil || u.result.Lease.Check() != nil || !s.intentIs(key) {
		return errPaused
	}
	return nil
}

// HasUpload lets the KSS router dispatch only Gallery's private sessions.
func (s *Service) HasUpload(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	return !s.closed.Load() && s.pending[token] != nil
}

// Recheck a long inbound body at the same boundaries as an outbound
// session. Never hold the writer lock while waiting on network input.
type ticketReader struct {
	ctx  context.Context
	s    *Service
	u    *pendingUpload
	r    io.Reader
	left int64
}

func (r *ticketReader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	if r.left == 0 {
		r.s.mu.Lock()
		r.s.expire()
		err := r.s.checkPendingMode(r.u, false)
		r.s.mu.Unlock()
		if err != nil {
			return 0, err
		}
		r.left = r.s.opt.Config.NetDial.ChunkBytes
	}
	n, e := r.r.Read(b[:min(int64(len(b)), r.left)])
	r.left -= int64(n)
	return n, e
}

// AcceptUploadStream consumes the ticket's single PUT. The untrusted body is
// read outside the state lock. It cannot enter the shared blob index or
// authorize provider I/O; those require a separately guarded commit.
func (s *Service) AcceptUploadStream(ctx context.Context, token string, length int64, body io.Reader) (UploadReceipt, error) {
	var zero UploadReceipt
	s.mu.Lock()
	s.expire()
	u := s.pending[token]
	if u == nil || u.receiving || u.ready {
		s.mu.Unlock()
		return zero, errStage
	}
	if body == nil || length != u.q.Size || ctx.Err() != nil || s.checkPending(u) != nil {
		_ = s.discard(token)
		s.mu.Unlock()
		return zero, errPaused
	}
	u.receiving = true
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	u.cancelInput = cancel
	if closer, ok := body.(io.ReadCloser); ok {
		stop := context.AfterFunc(readCtx, func() { _ = closer.Close() })
		defer stop()
	}
	s.mu.Unlock()

	h, m := sha1.New(), md5.New()
	input := &io.LimitedReader{R: &ticketReader{ctx: readCtx, s: s, u: u, r: body, left: s.opt.Config.NetDial.ChunkBytes}, N: length + 1}
	r := io.TeeReader(input, io.MultiWriter(h, m))
	var data []byte
	var stage Stage
	var err error
	if length > bufferLimit {
		stage, err = s.opt.Stages.NewStage(r, length)
	} else {
		data, err = io.ReadAll(r)
	}
	sha, md := hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(m.Sum(nil))

	s.mu.Lock()
	defer s.mu.Unlock()
	u.receiving = false
	u.cancelInput = nil
	if err != nil || input.N != 1 || length > bufferLimit && stage == nil || ctx.Err() != nil || sha != u.q.SHA1 || u.md5 != "" && md != u.md5 || s.checkPending(u) != nil {
		if stage != nil {
			_ = stage.Cleanup()
		}
		_ = s.discard(token)
		return zero, errStage
	}
	u.data, u.stage, u.md5, u.ready = data, stage, md, true
	meta, _ := json.Marshal(Row{"uploadId": token, "size": length, "sha1": sha, "md5": md, "storage": "local_kss_v1"})
	return UploadReceipt{UploadID: token, Size: length, SHA1: sha, MD5: md, CommitMeta: string(meta)}, nil
}

func mediaDraft(c Row, q Query, kind string, now int64) Row {
	// Exclude all provider and local path fields, including future selectors.
	draft := pick(c, "mimeType", "dateTaken", "dateModified", "title", "description", "geoInfo", "location", "exifInfo", "isFavorite", "specialTypeFlags", "address", "extraGPS", "duration", "width", "height", "orientation", "videoInfo")
	draft["fileName"], draft["groupId"], draft["type"], draft["status"] = q.FileName, q.AlbumID, kind, "custom"
	draft["sha1"], draft["size"] = q.SHA1, q.Size
	if text(draft["mimeType"]) == "" {
		if kind == "video" {
			draft["mimeType"] = "video/mp4"
		} else {
			draft["mimeType"] = "image/jpeg"
		}
	}
	for _, k := range []string{"dateTaken", "dateModified"} {
		if number(draft[k]) <= 0 {
			draft[k] = now
		}
	}
	return draft
}

func (s *Service) startMedia(ctx context.Context, e envelope, video bool, origin string) Response {
	c := e.content
	q := Query{AlbumID: first(c, "groupId", "albumId"), FileName: first(c, "fileName", "file_name"), SHA1: strings.ToLower(text(c["sha1"])), Size: number(c["size"])}
	kind := "image"
	if video {
		kind = "video"
	}
	expected := Row{"groupId": q.AlbumID, "fileName": q.FileName, "size": q.Size, "sha1": q.SHA1}
	// Xiaomi Gallery retries an interrupted admission carrying the temp
	// id/status/tag it saved from the first response. Accept those only for
	// status=="temp" and an unclaimed id; mediaDraft never copies them.
	if has(c, "status") || has(c, "id") || has(c, "tag") {
		if text(c["status"]) != "temp" {
			return invalid()
		}
		if has(c, "id") {
			reqID := text(c["id"])
			if !validID(reqID) || (s.state != nil && s.state.Items[reqID] != nil) {
				return invalid()
			}
			expected["id"] = reqID
		}
		if has(c, "tag") {
			reqTag := number(c["tag"])
			if reqTag <= 0 {
				return invalid()
			}
			expected["tag"] = reqTag
		}
	}
	if !safeSegment(q.FileName) || !validSHA1(q.SHA1) || q.Size <= 0 || s.policy.CheckAliases(e.parts, expected, "media") != nil {
		return invalid()
	}
	for _, part := range e.parts {
		if privateRecord(part) || has(part, "type") && part["type"] != kind || has(part, "status") && part["status"] != "temp" {
			return invalid()
		}
	}
	for token, u := range s.pending {
		if u.res == "" && (u.q.SHA1 == q.SHA1 || u.q.AlbumID == q.AlbumID && fold(u.q.FileName) == fold(q.FileName)) {
			if !u.receiving && s.checkPending(u) != nil {
				_ = s.discard(token)
				continue
			}
			if len(s.pending) >= pendingLimit {
				return failure(503, reasonPendingFull)
			}
			return failure(503, "GALLERY_PENDING_CONFLICT")
		}
	}
	if len(s.pending) >= pendingLimit {
		return failure(503, reasonPendingFull)
	}
	if s.claimsErr != nil || s.claims != nil && s.claims.blocked[q.AlbumID] {
		return failure(503, reasonClaimsInvalid)
	}
	key, err := s.opt.Intents.Read()
	if err != nil {
		return failure(503, reasonIntentHeld)
	}
	bind := func() (Target, AlbumData, error) { return s.binding(q.AlbumID) }
	target, before, err := bind()
	if err != nil && key != "" {
		return failure(503, reasonIntentHeld)
	}
	if err != nil {
		return s.bindingFailure()
	}
	q.AlbumLocalFile = text(object(s.state.Albums[q.AlbumID]["description"])["localFile"])
	draft := mediaDraft(c, q, kind, s.opt.Now().UnixMilli())
	md5Value, _ := e.field("md5")
	u := &pendingUpload{q: q, draft: draft, target: target, md5: strings.ToLower(text(md5Value))}
	if key != "" {
		u.result.DriveID = target.DriveID
		if target.FolderID == "" || !u.matchesIntent(key) {
			return failure(503, reasonIntentHeld)
		}
	}
	charge, err := s.policy.reserve(q.Size)
	if err != nil {
		return failure(503, "GALLERY_POLICY_DENIED")
	}
	admitted := false
	defer func() {
		if !admitted {
			s.policy.Release(charge)
		}
	}()
	var item Row
	if key != "" && q.Size > bufferLimit {
		item, admitted, err = s.reconcile(ctx, u, before, key)
		if err != nil {
			return failure(503, reasonIntentHeld)
		}
	} else {
		if key != "" && target.DriveID == "webdav" {
			u.result, err = s.recoverBuffer(ctx, u, before, key)
		} else {
			u.result, err = s.lookup.Lookup(ctx, q, bind, s.index)
		}
		if !s.intentIs(key) || err != nil && key != "" {
			return failure(503, reasonIntentHeld)
		}
		if key == "" && before.Published[receiptKey(q)].ID == "" && (err != nil || u.result.Kind == "localHit") {
			var dedupWrote bool
			var derr error
			item, dedupWrote, derr = s.instantDedup(ctx, u, kind, target, before)
			if derr != nil {
				admitted = dedupWrote
				return paused()
			}
			if item != nil {
				admitted = true
				err = nil
			}
		}
		if err != nil {
			return failure(503, "GALLERY_LOOKUP_REJECTED")
		}
		live, after, err := bind()
		if err != nil || live != target || !sameMap(before, after) {
			return s.bindingFailure()
		}
		if key != "" && !u.result.Registered {
			return failure(503, reasonIntentHeld)
		}
		if item == nil && u.result.Kind == "verifiedHit" && u.result.Registered {
			item, admitted, err = s.record(ctx, u, target, before, u.result.Hit, key)
			if err != nil {
				return paused()
			}
		}
	}
	if item != nil {
		return ok(Row{"fileExists": true, "uploadId": "", "upload_id": "", "content": item})
	}
	result := u.result
	if result.Lease == nil || result.AllowCreate != (target.FolderID == "") || result.Lease.Check() != nil {
		return paused()
	}
	u.id = s.nextID()
	draft["id"] = u.id
	if s.enqueue(u) != nil {
		return paused()
	}
	admitted = true
	kss := kssUpload(origin, u.token)
	kss["galleryItemId"] = u.id
	content := maps.Clone(draft)
	content["status"], content["tag"] = "temp", s.state.TagCounter+1
	return ok(Row{"fileExists": false, "uploadId": u.token, "upload_id": u.token, "kss": kss, "storage": Row{"kss": kss, "uploadId": u.token, "upload_id": u.token}, "content": content})
}

func commitToken(e envelope, thumb bool) (string, bool) {
	fields := append([]Row(nil), e.parts...)
	for _, part := range e.parts {
		if has(part, "kss") {
			r := object(part["kss"])
			if r == nil {
				return "", false
			}
			fields = append(fields, r)
		}
		if has(part, "commitMetas") {
			list := array(part["commitMetas"])
			if !thumb || len(list) != 1 {
				return "", false
			}
			entry, _ := list[0].(Row)
			meta := object(entry["kssCommit"])
			if text(entry["uploadId"]) == "" || text(entry["uploadId"]) != text(meta["meta"]) || !has(meta, "commit_meta") {
				return "", false
			}
			fields = append(fields, entry, meta)
		}
	}
	token := ""
	metas := 0
	for _, part := range fields {
		for _, k := range []string{"uploadId", "upload_id", "file_meta"} {
			if !has(part, k) {
				continue
			}
			id, ok := part[k].(string)
			if !ok || id == "" || (token != "" && id != token) {
				return "", false
			}
			token = id
		}
		for _, k := range []string{"commit_meta", "commit_metas"} {
			if has(part, k) {
				metas++
			}
		}
	}
	return token, token != "" && metas <= 1
}

// A rejected payload may still name one unambiguous, fully staged
// session. Discard only that ticket, never a different item or an active PUT.
func (s *Service) dropRejectedCommit(sub string, p Row) {
	m := itemRoute.FindStringSubmatch(sub)
	if m == nil || m[3] != "commit/thumbnail" && m[3] != "storage" {
		return
	}
	e, valid := unpack(p, false)
	if !valid {
		return
	}
	thumb := m[3] == "commit/thumbnail"
	token, valid := commitToken(e, thumb)
	if !valid {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.pending[token]; u != nil && u.ready && u.id == m[2] && thumb == (u.res != "") {
		_ = s.discard(token)
	}
}

func (s *Service) commit(ctx context.Context, e envelope, id string, video, thumb bool) Response {
	token, valid := commitToken(e, thumb)
	if !valid {
		return invalid()
	}
	u := s.pending[token]
	if u == nil || u.id != id || thumb != (u.res != "") || video && u.draft["type"] != "video" || !u.ready || u.receiving {
		return failure(409, "UPLOAD_NOT_READY")
	}
	defer s.discard(token)
	expected := Row{"groupId": u.q.AlbumID, "id": u.id, "sha1": u.q.SHA1, "size": u.q.Size, "md5": u.md5, "fileName": u.q.FileName, "uploadId": token, "resolution": u.res}
	if s.policy.CheckAliases(e.parts, expected, "commit") != nil {
		return failure(409, "COMMIT_META_MISMATCH")
	}
	if s.checkPending(u) != nil {
		if u.resume != nil || !s.intentIs("") {
			return failure(503, reasonIntentHeld)
		}
		return failure(503, "GALLERY_PENDING_INVALID")
	}
	if thumb {
		return s.commitThumb(ctx, u)
	}
	item, err := s.publish(ctx, u)
	if err != nil {
		if u.resume != nil || !s.intentIs("") {
			return failure(503, reasonIntentHeld)
		}
		return failure(503, "GALLERY_PUBLISH_REJECTED")
	}
	return ok(Row{"content": item})
}
