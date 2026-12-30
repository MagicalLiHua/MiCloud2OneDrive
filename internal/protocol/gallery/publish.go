package gallery

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"log"
	"maps"
	"strings"
	"time"

	"github.com/huali/m2od/internal/provider"
)

func sameMap(a, b AlbumData) bool {
	return a.Version == b.Version && maps.Equal(a.Albums, b.Albums) && maps.Equal(a.Published, b.Published)
}

func (u *pendingUpload) intentKey(folderID string) string {
	q := u.q
	var folder any
	if folderID != "" {
		folder = folderID
	}
	return digestTuple(q.AlbumID, q.AlbumLocalFile, q.FileName, q.Size, q.SHA1, u.draft["type"], u.result.DriveID, u.target.TargetPath, u.target.DisplayName, folder)
}

// A new folder is bound after writing the intent. In that case the
// pre-bind key has a null folder; the stream operation pins its resolved ID.
func (u *pendingUpload) matchesIntent(key string) bool {
	return key == u.intentKey(u.target.FolderID) || key == u.intentKey("")
}

func (s *Service) intentIs(key string) bool {
	got, err := s.opt.Intents.Read()
	return err == nil && got == key
}

func (s *Service) bound(u *pendingUpload, target Target, data AlbumData, key string) error {
	if !s.intentIs(key) {
		return errPaused
	}
	root, err := s.lookup.currentRoot()
	if err != nil || root.DriveID != u.result.DriveID || root.FolderID != u.result.RootFolderID {
		return errPaused
	}
	live, snapshot, err := s.binding(u.q.AlbumID)
	if err != nil || live != target || !sameMap(data, snapshot) {
		return errPaused
	}
	return nil
}

func makeUploadPin(q Query, t Target) provider.UploadPin {
	return provider.UploadPin{DriveID: t.DriveID, TargetParentID: t.FolderID, TargetPath: t.TargetPath, Name: q.FileName, SHA1: q.SHA1, Size: q.Size}
}

// resolve may create only after an unbound, exact album_absent and a refreshed
// single-page vacancy proof. Never replace a lost or renamed bound folder.
func (s *Service) resolve(ctx context.Context, u *pendingUpload, key string) (Target, AlbumData, error) {
	t := u.target
	result := u.result
	_, data, err := s.binding(u.q.AlbumID)
	if err != nil || s.bound(u, t, data, key) != nil || result.Lease.Check() != nil || ctx.Err() != nil {
		return Target{}, AlbumData{}, errPaused
	}
	var r provider.Item
	var e *provider.Error
	if !result.AllowCreate {
		if cached, ok := result.Lease.RefreshedDir(); ok {
			r = cached
		}
	}
	if r.ItemID == "" {
		r, e = s.opt.Provider.ResolveFolder(ctx, provider.FolderRequest{DriveID: result.DriveID, TargetParentID: t.FolderID, TargetPath: t.TargetPath, Create: result.AllowCreate})
	}
	if e != nil || !r.OK || !r.IsFolder || r.ItemID != r.FolderID || !validProviderID(r.ItemID) || r.ParentID != result.RootFolderID || r.ParentID == r.ItemID ||
		r.DriveID != result.DriveID || r.Name != t.DisplayName || r.Path != t.TargetPath || !validTag(r.ETag) ||
		!result.AllowCreate && r.ItemID != t.FolderID || s.bound(u, t, data, key) != nil || result.Lease.Check() != nil || ctx.Err() != nil {
		return Target{}, AlbumData{}, errPaused
	}
	if result.AllowCreate {
		t.DriveID, t.FolderID = r.DriveID, r.ItemID
		if !result.Lease.freshFolder(r.ItemID) || s.albums.Bind(u.q.AlbumID, t, data) != nil {
			return Target{}, AlbumData{}, errPaused
		}
		data.Albums = maps.Clone(data.Albums)
		data.Albums[u.q.AlbumID] = AlbumPin{DriveID: t.DriveID, FolderID: t.FolderID, DisplayName: t.DisplayName}
	}
	return t, data, nil
}

func (s *Service) putBuffer(ctx context.Context, u *pendingUpload, pin provider.UploadPin, guard func(string) error) (provider.Item, error) {
	sum := sha1.Sum(u.data)
	if int64(len(u.data)) != pin.Size || hex.EncodeToString(sum[:]) != pin.SHA1 || guard("create") != nil {
		return provider.Item{}, errPaused
	}
	created, e := s.opt.Provider.PutSafe(ctx, provider.PutSafeRequest{
		DriveID: pin.DriveID, TargetParentID: pin.TargetParentID, TargetPath: pin.TargetPath, Name: pin.Name, Size: pin.Size, SHA1: pin.SHA1, Data: u.data,
	})
	if e != nil || !streamMatches(created, pin) || created.SHA1 != pin.SHA1 {
		return provider.Item{}, errPaused
	}
	hit := created
	if vp, ok := s.opt.Provider.(interface{ VerifiedPutSafe() bool }); !ok || !vp.VerifiedPutSafe() {
		hit, e = s.opt.Provider.StatByID(ctx, created.ItemID)
		if e != nil || !streamMatches(hit, pin) || hit.ItemID != created.ItemID || hit.CTag != created.CTag {
			return provider.Item{}, errPaused
		}
	}
	if hit.SHA1 == "" || hit.SHA1Source == "input" {
		return verifyReadback(ctx, s.opt.Provider, pin, created)
	}
	return hit, nil
}

func (s *Service) publish(ctx context.Context, u *pendingUpload) (Row, error) {
	lease := u.result.Lease
	if lease.Refresh(ctx) != nil || s.checkPending(u) != nil || ctx.Err() != nil {
		return nil, errPaused
	}
	key := u.intentKey(u.target.FolderID)
	if u.resume != nil {
		key = u.resume.key // keep the original intent, including pre-bind keys
	} else if s.opt.Intents.Write(key) != nil {
		return nil, errPaused
	}
	target, data, err := s.resolve(ctx, u, key)
	if err != nil {
		return nil, errPaused
	}
	pin := makeUploadPin(u.q, target)
	consumed := false
	guard := func(phase string) error {
		if ctx.Err() != nil || s.pending[u.token] != u || s.bound(u, target, data, key) != nil {
			return errPaused
		}
		if phase == "create" {
			if consumed || lease.Consume(target) != nil {
				return errPaused
			}
			consumed = true
		} else if !consumed {
			return errPaused
		}
		return nil
	}
	var row Row
	finish := func(hit provider.Item) error {
		if !consumed || guard("verified") != nil {
			return errPaused
		}
		var e error
		row, _, e = s.register(ctx, u, target, data, hit, key)
		return e
	}
	if u.q.Size > bufferLimit {
		src := u.stage.Reader()
		if src == nil {
			return nil, errStage
		}
		_, err = streamPublish(ctx, s.opt.Provider, pin, src, s.opt.Journals, s.opt.Config.NetDial.ChunkBytes, guard, u.resume, finish)
	} else {
		var hit provider.Item
		hit, err = s.putBuffer(ctx, u, pin, guard)
		if err == nil {
			err = finish(hit)
		}
	}
	return row, err
}

func (s *Service) register(ctx context.Context, u *pendingUpload, target Target, data AlbumData, hit provider.Item, key string) (Row, bool, error) {
	if hit.ItemID == u.result.RootFolderID || s.index() == nil {
		return nil, false, errPaused
	}
	if _, claimed := s.index().owner[hit.ItemID]; claimed {
		return nil, false, errPaused
	}
	if err := s.albums.Publish(u.q, hit, data); err != nil {
		return nil, false, errPaused
	}
	pin := makeUploadPin(u.q, target)
	data.Published = maps.Clone(data.Published)
	data.Published[receiptKey(u.q)] = PublishedPin{AlbumID: u.q.AlbumID, ID: hit.ItemID, ETag: hit.ETag, CTag: hit.CTag}
	// All callers (putBuffer, streamPublish, reconcile) verify hit via a fresh
	// StatByID or content readback immediately before this local pin commit.
	if !streamMatches(hit, pin) || !validTag(hit.ETag) || !validTag(hit.CTag) || hit.SHA1 != u.q.SHA1 {
		return nil, false, errPaused
	}
	u.draft["dateModified"] = s.opt.Now().UnixMilli()
	return s.record(ctx, u, target, data, hit, key)
}

// A buffered WebDAV PUT may have registered its version before the ledger
// write failed. Without an owner, only readback of that exact receipt can
// supply the missing digest to the ordinary collision scan.
func (s *Service) recoverBuffer(ctx context.Context, u *pendingUpload, data AlbumData, key string) (LookupResult, error) {
	q, t := u.q, u.target
	plan := &lookupPlan{l: s.lookup, q: q, claims: s.index, binding: func() (Target, AlbumData, error) { return s.binding(q.AlbumID) }}
	if plan.prepare() != nil || plan.target != t || !sameMap(plan.data, data) || plan.pin.ID == "" || plan.pin.AlbumID != q.AlbumID {
		return LookupResult{}, errPaused
	}
	if plan.local != nil {
		return plan.lookup(ctx) // already published; normal owner checks apply
	}
	u.result.RootFolderID = plan.root.FolderID
	if _, owned := plan.index.owner[plan.pin.ID]; owned || s.bound(u, t, data, key) != nil {
		return LookupResult{}, errPaused
	}
	pin := makeUploadPin(q, t)
	receipt := provider.Item{OK: true, ItemID: plan.pin.ID, DriveID: t.DriveID, ParentID: t.FolderID,
		Name: q.FileName, Path: t.TargetPath + "/" + q.FileName, Size: q.Size, ETag: plan.pin.ETag, CTag: plan.pin.CTag}
	hit, err := verifyReadback(ctx, s.opt.Provider, pin, receipt)
	if err != nil || hit.ETag != receipt.ETag || s.bound(u, t, data, key) != nil {
		return LookupResult{}, errStreamProof
	}
	plan.recovered = &hit
	result, err := plan.lookup(ctx)
	if err != nil || !result.Registered || result.Hit.ItemID != hit.ItemID || result.Hit.ETag != hit.ETag || result.Hit.CTag != hit.CTag {
		return LookupResult{}, errStreamProof
	}
	return result, nil
}

// reconcile never starts a session. UploadStatus can itself settle a pending
// create-only PUT, so first authenticate the operation, folder and journal.
// Only a settled active range plus a new negative lease permits restaging.
func (s *Service) reconcile(ctx context.Context, u *pendingUpload, data AlbumData, key string) (row Row, charged bool, err error) {
	t, q := u.target, u.q
	pin := makeUploadPin(q, t)
	if !validStreamPin(pin) || ctx.Err() != nil {
		log.Printf("gallery reconcile fail=pin_or_ctx")
		return nil, false, errPaused
	}
	plan := &lookupPlan{l: s.lookup, q: q, claims: s.index, binding: func() (Target, AlbumData, error) { return s.binding(q.AlbumID) }}
	if plan.prepare() != nil || plan.target != t || !sameMap(plan.data, data) ||
		plan.local != nil && (plan.local.blob || plan.local.reuse || plan.pin.ID == "" ||
			plan.local.published != plan.pin.ID || plan.local.album != q.AlbumID || plan.local.file != q.FileName) {
		log.Printf("gallery reconcile fail=prepare")
		return nil, false, errPaused
	}
	u.result.RootFolderID = plan.root.FolderID
	op := streamOperation(pin)
	j, e := s.opt.Journals.OpenJournal(op)
	if e != nil || j == nil {
		log.Printf("gallery reconcile fail=journal_open")
		return nil, false, errJournal
	}
	defer func() {
		if j.Close() != nil {
			err = errJournal
		}
	}()
	step := s.opt.Config.NetDial.ChunkBytes
	logRec := streamLog{journal: j, streamBody: streamBody{OperationID: op}}
	if logRec.load(q.Size, step) != nil || logRec.previous == nil {
		log.Printf("gallery reconcile fail=journal_load phase=%s", logRec.Phase)
		return nil, false, errJournal
	}
	guard := func() bool { return ctx.Err() == nil && s.bound(u, t, data, key) == nil }
	if _, e := plan.directory(ctx); e != nil || !guard() {
		log.Printf("gallery reconcile fail=directory")
		return nil, false, errPaused
	}
	reply, remote := s.opt.Provider.UploadStatus(ctx, op)
	if remote != nil || !reply.OK || !reply.Settled || reply.OperationID != op || !guard() {
		st, code := 0, ""
		if remote != nil {
			st, code = remote.Status, remote.Code
		}
		log.Printf("gallery reconcile fail=upload_status status=%d code=%s state=%s ok=%v settled=%v", st, code, reply.State, reply.OK, reply.Settled)
		return nil, false, errStreamSession
	}
	if reply.State == "active" {
		off, e := streamOffset(reply, pin.Size, logRec.offsets())
		if e != nil || plan.pin.ID != "" {
			log.Printf("gallery reconcile fail=stream_offset")
			return nil, false, errStreamSession
		}
		if verifier, ok := s.opt.Provider.(interface {
			OwnUploadPlaceholder(context.Context, string, provider.UploadPin, string, int64, provider.Item) bool
		}); ok {
			plan.placeholder = func(ctx context.Context, item provider.Item) bool {
				return verifier.OwnUploadPlaceholder(ctx, op, pin, plan.root.FolderID, off, item)
			}
		}
		result, e := plan.lookup(ctx)
		if e != nil || result.Kind != "targetedMiss" || result.Lease == nil || !guard() {
			log.Printf("gallery reconcile fail=resume_lookup kind=%s err=%v", result.Kind, e != nil)
			return nil, false, errPaused
		}
		u.result = result
		u.resume = &streamResume{key: key, previous: logRec.previous, offset: off}
		return nil, false, nil
	}
	receipt, e := logRec.receipt(reply, pin)
	if e != nil || receipt.ItemID == plan.root.FolderID {
		log.Printf("gallery reconcile fail=receipt")
		return nil, false, errStreamProof
	}
	hit, e := s.verifyStamped(ctx, pin, receipt, logRec.Stamp, step)
	if e != nil || !guard() {
		log.Printf("gallery reconcile fail=verify_stamped err=%v", e != nil)
		return nil, false, errStreamProof
	}
	// Run the normal collision and ownership checks even on stores that
	// omit SHA-1 from list/stat. Only this exact readback can fill the gap.
	plan.recovered = &hit
	result, e := plan.lookup(ctx)
	if e != nil || result.Kind != "verifiedHit" || result.Hit.ItemID != hit.ItemID || result.Hit.CTag != hit.CTag || result.Hit.ETag != hit.ETag || !guard() {
		log.Printf("gallery reconcile fail=lookup_after kind=%s err=%v", result.Kind, e != nil)
		return nil, false, errStreamProof
	}
	// Keep the verified version pinned across a failure between the local
	// receipt and ledger writes. Append also checks the journal predecessor.
	if logRec.Phase != "verified" {
		version := digestTuple(hit.ItemID, hit.CTag)
		if logRec.save("verified", 0, &version) != nil || !guard() {
			log.Printf("gallery reconcile fail=journal_verified")
			return nil, false, errJournal
		}
	}
	if result.Registered {
		row, charged, err = s.record(ctx, u, t, data, hit, key)
	} else {
		row, charged, err = s.register(ctx, u, t, data, hit, key)
	}
	if err == nil && j.Remove() != nil {
		err = errJournal
	}
	return row, charged, err
}

// record is the only transition from a verified provider receipt to an
// acknowledged Gallery row. A prior exact registration is a read-only ACK.
// The bool retains admission only for a successful ACK or possible mutation.
func (s *Service) record(ctx context.Context, u *pendingUpload, t Target, data AlbumData, hit provider.Item, key string) (Row, bool, error) {
	q := u.q
	pin := data.Published[receiptKey(q)]
	if t.FolderID == "" || !streamMatches(hit, makeUploadPin(q, t)) || hit.SHA1 != q.SHA1 ||
		pin.ID != hit.ItemID || pin.AlbumID != q.AlbumID || pin.CTag != hit.CTag {
		return nil, false, errPaused
	}
	guard := func() error { return s.bound(u, t, data, key) }
	if guard() != nil || ctx.Err() != nil {
		return nil, false, errPaused
	}
	var prior Row
	for _, it := range s.state.Items {
		if text(it["_cloudpierItemId"]) != hit.ItemID && text(it["claimId"]) != hit.ItemID &&
			!(text(it["groupId"]) == q.AlbumID && fold(text(it["fileName"])) == fold(q.FileName)) &&
			!(strings.EqualFold(text(it["sha1"]), q.SHA1) && number(it["size"]) == q.Size) {
			continue
		}
		if prior != nil || it["_cloudpierItemId"] != hit.ItemID || truthy(it["_fileId"]) || privateRecord(it) || it["status"] != "custom" ||
			it["groupId"] != q.AlbumID || it["type"] != u.draft["type"] || it["fileName"] != q.FileName || it["sha1"] != q.SHA1 || number(it["size"]) != q.Size {
			return nil, false, errPaused
		}
		prior = it
	}
	wrote := prior == nil
	if wrote {
		if u.id == "" {
			u.id = s.nextID()
		}
		if u.id == "" || s.state.Items[u.id] != nil {
			return nil, false, errPaused
		}
		prior = maps.Clone(u.draft)
		prior["id"], prior["_cloudpierItemId"], prior["_dedupMatchType"] = u.id, hit.ItemID, "album_rule"
		tx := s.begin()

		tx.upsert(prior, false)
		if err := s.save(ctx, tx, guard); err != nil {
			return nil, tx.writeAttempted, err
		}
	}
	if ctx.Err() != nil || guard() != nil {
		return nil, wrote, errPaused
	}
	if key != "" && s.opt.Intents.Clear(key) != nil {
		return nil, true, errPaused
	}
	return s.formatItem(prior, s.thumbnailFiles(ctx)), true, nil
}

// verifyStamped deduplicates and detaches stamped full-file readback during
// reconcile so a caller's shorter HTTP timeout does not discard progress on
// large videos. Every cache hit still re-runs a fresh StatByID check.
func (s *Service) verifyStamped(ctx context.Context, pin provider.UploadPin, receipt provider.Item, stamp string, step int64) (provider.Item, error) {
	key := digestTuple(receipt.ItemID, receipt.CTag, pin.SHA1, stamp)
	s.stampMu.Lock()
	cached := s.stampCache[key]
	s.stampMu.Unlock()
	if cached {
		row, e := s.opt.Provider.StatByID(ctx, receipt.ItemID)
		if e != nil || row.ItemID != receipt.ItemID || row.CTag != receipt.CTag || !streamMatches(row, pin) {
			s.stampMu.Lock()
			delete(s.stampCache, key)
			s.stampMu.Unlock()
			return provider.Item{}, errStreamProof
		}
		row.SHA1, row.SHA1Source = pin.SHA1, "content"
		return row, nil
	}
	s.stampMu.Lock()
	if s.stampJobs == nil {
		s.stampJobs = make(map[string]*stampJob)
	}
	job := s.stampJobs[key]
	if job == nil {
		job = &stampJob{done: make(chan struct{})}
		s.stampJobs[key] = job
		vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
		go func() {
			defer cancel()
			item, err := verifyStampedReadback(vctx, s.opt.Provider, pin, receipt, stamp, step)
			job.item, job.err = item, err
			s.stampMu.Lock()
			if err == nil {
				if s.stampCache == nil || len(s.stampCache) >= 64 {
					s.stampCache = make(map[string]bool)
				}
				s.stampCache[key] = true
			}
			delete(s.stampJobs, key)
			s.stampMu.Unlock()
			close(job.done)
		}()
	}
	s.stampMu.Unlock()
	select {
	case <-job.done:
		return job.item, job.err
	case <-ctx.Done():
		return provider.Item{}, errStreamProof
	}
}
