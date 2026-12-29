package gallery

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"maps"
	"strings"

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
	r, e := s.opt.Provider.ResolveFolder(ctx, provider.FolderRequest{DriveID: result.DriveID, TargetParentID: t.FolderID, TargetPath: t.TargetPath, Create: result.AllowCreate})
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
	hit, e := s.opt.Provider.StatByID(ctx, created.ItemID)
	if e != nil || !streamMatches(hit, pin) || hit.ItemID != created.ItemID || hit.CTag != created.CTag {
		return provider.Item{}, errPaused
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
	if s.opt.Intents.Write(key) != nil {
		return nil, errPaused
	}
	// Never erase an uncertain intent. A lost response is reconciled only
	// through a subsequent live, registered hit with exactly this tuple.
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
	var hit provider.Item
	if u.q.Size > bufferLimit {
		src := u.stage.Reader()
		if src == nil {
			return nil, errStage
		}
		hit, err = StreamPublish(ctx, s.opt.Provider, pin, src, s.opt.Journals, s.opt.Config.NetDial.ChunkBytes, guard)
	} else {
		hit, err = s.putBuffer(ctx, u, pin, guard)
	}
	if err != nil || !consumed || hit.ItemID == u.result.RootFolderID || guard("verified") != nil {
		return nil, errPaused
	}
	if s.index() == nil {
		return nil, errPaused
	}
	if _, claimed := s.index().owner[hit.ItemID]; claimed {
		return nil, errPaused
	}
	if err = s.albums.Publish(u.q, hit, data); err != nil {
		return nil, errPaused
	}
	data.Published = maps.Clone(data.Published)
	data.Published[receiptKey(u.q)] = PublishedPin{AlbumID: u.q.AlbumID, ID: hit.ItemID, ETag: hit.ETag, CTag: hit.CTag}
	fresh, e := s.opt.Provider.StatByID(ctx, hit.ItemID)
	if e != nil || !streamMatches(fresh, pin) || fresh.ItemID != hit.ItemID || fresh.CTag != hit.CTag ||
		fresh.SHA1 == "" && ((hit.SHA1Source != "content" && hit.SHA1Source != "content_readback") || fresh.ETag != hit.ETag) {
		return nil, errPaused
	}
	fresh.SHA1 = hit.SHA1
	u.draft["dateModified"] = s.opt.Now().UnixMilli()
	row, _, err := s.record(ctx, u, target, data, fresh, key)
	return row, err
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
