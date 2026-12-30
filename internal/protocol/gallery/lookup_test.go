package gallery

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huali/m2od/internal/provider"
)

const lookupRootJSON = `{"driveId":"drive","folderId":"root"}`

type lookupFixture struct {
	provider.StorageProvider // unexpected provider operations panic
	t                        *testing.T
	dir                      string
	now                      time.Time
	lookup                   *TargetedLookup
	q                        Query
	target                   Target
	data                     AlbumData
	idx                      *Claims
	folder, root, file       provider.Item
	resolveErr               *provider.Error
	pages                    map[string]provider.ListResult
	resolves                 []provider.FolderRequest
	stats                    []string
	lists                    []provider.ListOptions
}

func newLookupFixture(t *testing.T, absent bool) *lookupFixture {
	t.Helper()
	f := &lookupFixture{t: t, dir: t.TempDir(), now: time.Unix(100, 0)}
	if err := os.WriteFile(filepath.Join(f.dir, "gallery-steady-root.json"), []byte(lookupRootJSON), 0600); err != nil {
		t.Fatal(err)
	}
	f.q = Query{AlbumID: "11", AlbumLocalFile: "DCIM/Fixture", FileName: "example.jpg", SHA1: strings.Repeat("a", 40), Size: 123}
	f.data = AlbumData{Version: 1, Albums: map[string]AlbumPin{"12": {DriveID: "drive", FolderID: "sibling", DisplayName: "Neighbor"}}, Published: map[string]PublishedPin{}}
	f.target = Target{DisplayName: "Fixture", TargetPath: "MiCloud/gallery/albums/Fixture", AlbumLocalFile: f.q.AlbumLocalFile}
	f.folder = provider.Item{OK: true, IsFolder: true, DriveID: "drive", ItemID: "target", FolderID: "target", ParentID: "root",
		Path: f.target.TargetPath, Name: f.target.DisplayName, ETag: "v1"}
	f.root = provider.Item{OK: true, IsFolder: true, DriveID: "drive", ItemID: "root", ParentID: "gallery",
		Path: "MiCloud/gallery/albums", Name: "albums", ETag: "v1", ChildCount: 1}
	f.file = provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "file", Name: f.q.FileName,
		Path: f.target.TargetPath + "/" + f.q.FileName, SHA1: f.q.SHA1, Size: f.q.Size, ETag: "meta", CTag: "content"}
	f.pages = make(map[string]provider.ListResult)
	dir := f.folder
	if !absent {
		f.bind("target")
	} else {
		dir = f.root
		f.resolveErr = &provider.Error{Status: 404, Stage: "album", Code: "album_absent"}
	}
	page := provider.ListResult{OK: true, Complete: true, Folder: dir.Path, FolderID: dir.ItemID, DriveID: dir.DriveID, Limit: 199, UpdatedAt: f.now.UnixMilli()}
	if absent {
		page.Items = []provider.Item{{OK: true, DriveID: "drive", ParentID: "root", ItemID: "sibling", IsFolder: true, Name: "Neighbor", ETag: "a"}}
	}
	f.pages[""] = page
	f.setClaims(map[string]Row{})
	f.lookup = NewTargetedLookup(f, f.dir, "MiCloud", 8<<20, func() time.Time { return f.now })
	return f
}

func (f *lookupFixture) bind(id string) {
	f.target.FolderID, f.target.DriveID = id, "drive"
	f.data.Albums[f.q.AlbumID] = AlbumPin{DriveID: "drive", FolderID: id, DisplayName: f.target.DisplayName}
}

func (f *lookupFixture) setClaims(items map[string]Row, reservations ...Reservation) {
	f.t.Helper()
	idx, err := BuildSteadyClaims(&State{Items: items}, reservations)
	if err != nil {
		f.t.Fatal(err)
	}
	f.idx = idx
}

func (f *lookupFixture) pin() {
	f.data.Published[receiptKey(f.q)] = PublishedPin{AlbumID: f.q.AlbumID, ID: f.file.ItemID, ETag: "old", CTag: f.file.CTag}
}

func (f *lookupFixture) showFile() {
	p := f.pages[""]
	p.Items = []provider.Item{f.file}
	f.pages[""] = p
	f.folder.ChildCount = 1
}

func (f *lookupFixture) ResolveFolder(_ context.Context, r provider.FolderRequest) (provider.Item, *provider.Error) {
	f.resolves = append(f.resolves, r)
	return f.folder, f.resolveErr
}

func (f *lookupFixture) StatByID(_ context.Context, id string) (provider.Item, *provider.Error) {
	f.stats = append(f.stats, id)
	switch id {
	case "root":
		return f.root, nil
	case "file":
		return f.file, nil
	default:
		f.t.Fatalf("unexpected stat %q", id)
		return provider.Item{}, nil
	}
}

func (f *lookupFixture) ListPage(_ context.Context, o provider.ListOptions) (provider.ListResult, *provider.Error) {
	f.lists = append(f.lists, o)
	if _, ok := f.pages[o.Cursor]; !ok {
		f.t.Fatalf("unexpected cursor %q", o.Cursor)
	}
	return f.pages[o.Cursor], nil
}

func (f *lookupFixture) run() (LookupResult, error) {
	return f.lookup.Lookup(f.t.Context(), f.q, func() (Target, AlbumData, error) { return f.target, f.data, nil }, func() *Claims { return f.idx })
}

func (f *lookupFixture) want(kind string) LookupResult {
	f.t.Helper()
	res, err := f.run()
	if err != nil || res.Kind != kind {
		f.t.Fatalf("expected %s, got %+v err=%v", kind, res, err)
	}
	return res
}

func (f *lookupFixture) hold() {
	f.t.Helper()
	res, err := f.run()
	if !errors.Is(err, ErrDedupUnavailable) || res.Lease != nil || res.AllowCreate || res.Hit.ItemID != "" {
		f.t.Fatalf("wanted hold: result=%+v err=%v", res, err)
	}
}

func TestLookupHitAndRegistration(t *testing.T) {
	f := newLookupFixture(t, false)
	f.showFile()
	hit := f.want("verifiedHit")
	if hit.Registered || hit.Hit != f.file || hit.Lease != nil || len(f.data.Published) != 0 {
		t.Fatal("inferred registration")
	}
	f.pin()
	if r := f.want("verifiedHit"); !r.Registered || r.Hit != f.file || r.Lease != nil {
		t.Fatal("missing receipt")
	}
	if len(f.stats) != 2 || len(f.resolves) != 2 || len(f.lists) != 2 {
		t.Fatal("expected two fresh scans and independent stats")
	}
	f.file.ETag = "different"
	f.hold() // listing and fresh stat no longer agree
}

func TestLookupCanonicalOwnerAndLocalHolds(t *testing.T) {
	f := newLookupFixture(t, false)
	row := Row{"groupId": f.q.AlbumID, "fileName": f.q.FileName, "sha1": strings.ToUpper(f.q.SHA1), "size": f.q.Size, "status": "custom", "_cloudpierItemId": "file"}
	f.setClaims(map[string]Row{"a": row})
	f.hold() // claimed ID without a durable receipt
	f.pin()
	if r := f.want("verifiedHit"); !r.Registered || r.Hit.ETag != "meta" {
		t.Fatal("metadata-only change should be accepted")
	}
	f.file.CTag = "changed"
	f.hold()
	row["_fileId"] = "local"
	f.setClaims(map[string]Row{"a": row})
	if r := f.want("localHit"); r.Registered || r.Lease != nil || r.Hit.ItemID != "" {
		t.Fatal("blob must not authorize reuse")
	}
	delete(row, "_fileId")
	row["groupId"] = "12"
	f.setClaims(map[string]Row{"a": row})
	f.want("localHit")
	if len(f.resolves)+len(f.lists) != 0 || len(f.stats) != 2 {
		t.Fatal("unexpected provider calls")
	}
}

func TestLookupConflictPreservation(t *testing.T) {
	f := newLookupFixture(t, false)
	a := Row{"groupId": "11", "fileName": f.q.FileName, "sha1": f.q.SHA1, "size": f.q.Size, "status": "custom", "_cloudpierItemId": "file"}
	f.pin()
	for _, b := range []Row{
		{"groupId": "12", "fileName": "other", "sha1": f.q.SHA1, "size": f.q.Size, "status": "custom"},
		{"groupId": "12", "fileName": "other", "claimId": "file", "status": "deleted"},
		{"groupId": "11", "fileName": strings.ToUpper(f.q.FileName), "status": "deleted"},
		{"groupId": "12", "fileName": "other", "sha1": f.q.SHA1, "size": f.q.Size, "status": "deleted"},
	} {
		f.setClaims(map[string]Row{"a": a, "b": b})
		f.hold()
	}
	for _, changes := range []Row{{"file_name": "other"}, {"albumId": "12"}, {"claimId": "other"}, {"size": 0}} {
		row := maps.Clone(a)
		maps.Copy(row, changes)
		if _, err := BuildSteadyClaims(&State{Items: map[string]Row{"a": row}}, nil); err == nil {
			t.Fatalf("accepted aliases: %v", changes)
		}
	}
	r := Reservation{AlbumID: "11", FileName: strings.ToUpper(f.q.FileName), ClaimID: "file"}
	f.setClaims(map[string]Row{}, r, r)
	f.hold()
	r.AlbumID, r.SHA1, r.Size = "12", f.q.SHA1, f.q.Size
	f.setClaims(map[string]Row{}, r)
	f.hold()
	if len(f.stats)+len(f.resolves)+len(f.lists) != 0 {
		t.Fatal("local conflicts must precede network access")
	}
	r.SHA1, r.Size = "", 0
	f.setClaims(map[string]Row{}, r)
	f.showFile()
	f.hold()
	if len(f.stats) != 0 {
		t.Fatal("reserved provider ID should block even a correct remote tuple")
	}
}

func TestLookupMissRefreshAndSingleUse(t *testing.T) {
	f := newLookupFixture(t, false)
	result := f.want("targetedMiss")
	s := result.Lease
	if s == nil || result.AllowCreate || result.DriveID != "drive" || result.RootFolderID != "root" || s.Check() != nil || s.Refresh(t.Context()) != nil {
		t.Fatal("missing negative proof")
	}
	if len(f.resolves) != 2 || len(f.lists) != 2 || len(f.stats) != 0 {
		t.Fatal("wrong scan count")
	}
	for i, o := range f.lists {
		if o.FolderPath != f.target.TargetPath || o.Limit != 199 || o.Cursor != "" || !o.Refresh ||
			f.resolves[i] != (provider.FolderRequest{TargetPath: o.FolderPath, DriveID: "drive", TargetParentID: "target"}) {
			t.Fatalf("wrong scan: %+v", o)
		}
	}
	var wg sync.WaitGroup
	var wins atomic.Int32
	for range 10 {
		wg.Go(func() {
			if s.Consume(f.target) == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 || s.Check() == nil || s.Refresh(t.Context()) == nil {
		t.Fatal("lease was resurrected or consumed more than once")
	}
	before := f.want("targetedMiss").Lease
	if before.Consume(f.target) == nil || before.Refresh(t.Context()) == nil {
		t.Fatal("consumption must require refresh")
	}
}

func TestLookupAbsenceOnlyFromPinnedSiblingVacancy(t *testing.T) {
	f := newLookupFixture(t, true)
	r := f.want("targetedAbsent")
	if !r.AllowCreate || r.Lease == nil || r.Lease.Refresh(t.Context()) != nil {
		t.Fatal("vacancy not proven")
	}
	if len(f.lists) != 2 || len(f.stats) != 2 || len(f.resolves) != 2 {
		t.Fatal("wrong number of parent probes")
	}
	for i, o := range f.lists {
		if o.FolderPath != f.root.Path || f.stats[i] != "root" || f.resolves[i].Create || f.resolves[i].TargetParentID != "" {
			t.Fatal("unexpected mutation or scope")
		}
	}
	f.bind("fresh")
	if err := r.Lease.Consume(f.target); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sibling", "root", "file"} {
		g := newLookupFixture(t, true)
		g.setClaims(map[string]Row{"a": {"claimId": "file", "status": "deleted"}})
		s := g.want("targetedAbsent").Lease
		if err := s.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		g.bind(id)
		if s.Consume(g.target) == nil {
			t.Fatalf("reused reserved folder ID %q", id)
		}
	}
}

func TestLookupUnconfirmedAbsenceRefusesCreation(t *testing.T) {
	for _, failure := range []*provider.Error{nil, {Status: 404, Code: "not_found"}, {Status: 503, Code: "album_absent"}} {
		f := newLookupFixture(t, true)
		f.resolveErr = failure
		f.hold()
		if len(f.lists)+len(f.stats) != 0 {
			t.Fatal("unconfirmed absence must not trigger sibling scan")
		}
	}
	bound := newLookupFixture(t, false)
	bound.resolveErr = &provider.Error{Status: 404, Code: "album_absent"}
	bound.hold()
	for _, bad := range []string{"paged", "missing", "case", "root"} {
		f := newLookupFixture(t, true)
		page := f.pages[""]
		switch bad {
		case "paged":
			page.Cursor, page.HasMore = "next", true
		case "missing":
			page.Items = nil
			f.root.ChildCount = 0
		case "case":
			page.Items = append(page.Items, provider.Item{OK: true, DriveID: "drive", ParentID: "root", ItemID: "collision", Name: "fIXTURE", ETag: "E", CTag: "C"})
			f.root.ChildCount++
		case "root":
			f.root.ItemID = "other"
		}
		f.pages[""] = page
		f.hold()
	}
}

func TestLookupEntireLiveFolderRequired(t *testing.T) {
	for _, bad := range []string{"wrong case", "hash conflict", "unknown hash", "weak version", "duplicate later", "wrong drive", "stale", "partial", "cursor loop", "count", "missing pin", "changed pin"} {
		t.Run(bad, func(t *testing.T) {
			f := newLookupFixture(t, false)
			f.showFile()
			first := f.pages[""]
			first.Cursor, first.HasMore = "next", true
			last := first
			last.Cursor, last.RequestCursor, last.HasMore, last.Items = "", "next", false, nil
			x := f.file
			switch bad {
			case "wrong case":
				first.Items[0].Name, first.Items[0].Path = strings.ToUpper(x.Name), ""
			case "hash conflict":
				first.Items[0].Name, first.Items[0].Path = "other", ""
			case "unknown hash":
				first.Items[0].Name, first.Items[0].Path, first.Items[0].SHA1 = "other", "", ""
			case "weak version":
				first.Items[0].ETag = `W/"stale"`
			case "duplicate later":
				x.ItemID = "other"
				last.Items = []provider.Item{x}
				f.folder.ChildCount++
			case "wrong drive":
				last.DriveID = "wrong"
			case "stale":
				last.UpdatedAt--
			case "partial":
				last.Complete = false
			case "cursor loop":
				last.Cursor, last.HasMore, last.Items = "next", true, []provider.Item{x}
			case "count":
				f.folder.ChildCount++
			case "missing pin":
				f.pin()
				first.Items[0].ItemID = "other"
			case "changed pin":
				f.pin()
				first.Items[0].CTag = "other"
			}
			f.pages[""], f.pages["next"] = first, last
			f.hold()
			if len(f.stats) != 0 {
				t.Fatal("attempted stat before full scan succeeded")
			}
		})
	}
	f := newLookupFixture(t, false)
	f.showFile()
	first := f.pages[""]
	first.HasMore, first.Cursor = true, "next"
	last := first
	last.HasMore, last.Cursor, last.RequestCursor, last.Items = false, "", "next", nil
	f.pages[""], f.pages["next"] = first, last
	f.want("verifiedHit")
	if len(f.lists) != 2 || f.lists[1].Refresh || f.lists[1].Cursor != "next" || f.lists[1].FolderPath != f.lists[0].FolderPath {
		t.Fatal("cursor scope changed")
	}
}

func TestLookupRevocationSticky(t *testing.T) {
	for _, change := range []string{"claims", "root", "target", "receipt", "expired", "clock rollback", "remote version", "concurrent failed scan", "new file"} {
		t.Run(change, func(t *testing.T) {
			f := newLookupFixture(t, false)
			s := f.want("targetedMiss").Lease
			switch change {
			case "claims":
				f.setClaims(map[string]Row{})
			case "root":
				if err := os.WriteFile(filepath.Join(f.dir, "gallery-steady-root.json"), []byte(`{"driveId":"drive","folderId":"another"}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "target":
				f.target.AlbumLocalFile = "elsewhere"
			case "receipt":
				f.pin()
			case "expired":
				f.now = f.now.Add(90 * time.Second)
			case "clock rollback":
				f.now = f.now.Add(-time.Second)
			case "remote version":
				f.folder.ETag = "changed"
			case "new file":
				f.showFile()
			case "concurrent failed scan":
				p := f.pages[""]
				p.Complete = false
				f.pages[""] = p
				f.hold()
				p.Complete = true
				f.pages[""] = p
				f.want("targetedMiss")
			}
			if s.Refresh(t.Context()) == nil {
				t.Fatal("expected revocation")
			}
			f.now = time.Unix(100, 0)
			if s.Check() == nil || s.Consume(f.target) == nil {
				t.Fatal("revoked proof resurrected")
			}
		})
	}
}

func TestLookupRootPinIntegrity(t *testing.T) {
	for _, bad := range []string{"missing", "symlink", "hardlink", "permissions", "extra field", "duplicate", "wrong type", "unsafe id"} {
		t.Run(bad, func(t *testing.T) {
			f := newLookupFixture(t, false)
			file := filepath.Join(f.dir, "gallery-steady-root.json")
			var err error
			switch bad {
			case "missing":
				err = os.Remove(file)
			case "symlink":
				if err := os.Rename(file, file+".real"); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(file+".real", file)
			case "hardlink":
				err = os.Link(file, file+".copy")
			case "permissions":
				err = os.Chmod(file, 0644)
			case "extra field":
				err = os.WriteFile(file, []byte(`{"driveId":"drive","folderId":"root","x":0}`), 0600)
			case "duplicate":
				err = os.WriteFile(file, []byte(`{"driveId":"wrong","dr\u0069veId":"drive","folderId":"root"}`), 0600)
			case "wrong type":
				err = os.WriteFile(file, []byte(`{"driveId":"drive","folderId":1}`), 0600)
			case "unsafe id":
				err = os.WriteFile(file, []byte(`{"driveId":"drive","folderId":"a/b"}`), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			f.hold()
			if len(f.resolves) != 0 {
				t.Fatal("invalid root used for provider request")
			}
		})
	}
}

func TestLookupIgnoresUnrelatedDuplicateSHA1(t *testing.T) {
	f := newLookupFixture(t, false)
	dupSHA := strings.Repeat("b", 40)
	p := f.pages[""]
	p.Items = []provider.Item{
		{OK: true, DriveID: "drive", ParentID: "target", ItemID: "old1", Name: "dup1.jpg", Path: f.target.TargetPath + "/dup1.jpg", SHA1: dupSHA, Size: 50, ETag: "e1", CTag: "c1"},
		{OK: true, DriveID: "drive", ParentID: "target", ItemID: "old2", Name: "dup2.jpg", Path: f.target.TargetPath + "/dup2.jpg", SHA1: dupSHA, Size: 50, ETag: "e2", CTag: "c2"},
	}
	f.pages[""] = p
	f.folder.ChildCount = 2
	f.want("targetedMiss")

	// Duplicate target SHA-1 must still fail closed.
	p.Items = append(p.Items,
		provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "t1", Name: f.q.FileName, Path: f.target.TargetPath + "/" + f.q.FileName, SHA1: f.q.SHA1, Size: f.q.Size, ETag: "e3", CTag: "c3"},
		provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "t2", Name: "other_copy.jpg", Path: f.target.TargetPath + "/other_copy.jpg", SHA1: f.q.SHA1, Size: f.q.Size, ETag: "e4", CTag: "c4"},
	)
	f.pages[""] = p
	f.folder.ChildCount = 4
	f.hold()
}

type deltaLookupFixture struct {
	*lookupFixture
	calls []string
	fn    func(deltaLink string) (provider.DeltaResult, *provider.Error)
}

func (d *deltaLookupFixture) DeltaFolder(_ context.Context, _ provider.FolderRequest, deltaLink string, limit int) (provider.DeltaResult, *provider.Error) {
	if limit != 999 {
		d.t.Fatalf("expected delta limit 999, got %d", limit)
	}
	d.calls = append(d.calls, deltaLink)
	return d.fn(deltaLink)
}

func TestLookupDeltaIncrementalAndDriftReset(t *testing.T) {
	base := newLookupFixture(t, false)
	d := &deltaLookupFixture{lookupFixture: base}
	d.lookup = NewTargetedLookup(d, d.dir, "MiCloud", 8<<20, func() time.Time { return d.now })
	itemA := provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "a", Name: "a.jpg", Path: d.target.TargetPath + "/a.jpg", SHA1: strings.Repeat("b", 40), Size: 10, ETag: "e1", CTag: "c1"}
	d.folder.ChildCount = 1
	step := 0
	d.fn = func(link string) (provider.DeltaResult, *provider.Error) {
		step++
		switch step {
		case 1:
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d1", Reset: true, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{itemA}}, nil
		case 2:
			// Unchanged incremental delta refreshes lease cleanly.
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d2", Reset: false, UpdatedAt: d.now.UnixMilli()}, nil
		case 3:
			// Clean lookup before refresh.
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d3", Reset: false, UpdatedAt: d.now.UnixMilli()}, nil
		case 4:
			// New target file appears in incremental delta -> lease refresh must revoke!
			d.folder.ChildCount = 2
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d4", Reset: false, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{d.file}}, nil
		case 5:
			// ChildCount drift on incremental -> triggers automatic fresh baseline reset.
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d5", Reset: false, UpdatedAt: d.now.UnixMilli()}, nil
		case 6:
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d6", Reset: true, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{itemA, d.file}}, nil
		default:
			d.t.Fatalf("unexpected delta step %d", step)
			return provider.DeltaResult{}, nil
		}
	}
	res := d.want("targetedMiss")
	if err := res.Lease.Refresh(t.Context()); err != nil {
		t.Fatalf("expected clean incremental refresh, got %v", err)
	}
	if d.calls[0] != "" || d.calls[1] != "d1" {
		t.Fatalf("unexpected delta tokens: %v", d.calls)
	}
	// Step 3/4: new conflicting file appears incrementally -> Refresh revokes, then drift resets baseline.
	res2 := d.want("targetedMiss")
	if err := res2.Lease.Refresh(t.Context()); err == nil {
		t.Fatal("expected refresh revocation when incremental delta returns target file")
	}
	// Force drift on step 5 (childCount=2 while cache only has itemA after mock).
	d.lookup.setDelta(d.q.AlbumID, &folderDeltaCache{driveID: "drive", folderID: "target", path: d.target.TargetPath, deltaLink: "stale", items: map[string]provider.Item{"a": itemA}})
	hit := d.want("verifiedHit")
	if hit.Hit.ItemID != d.file.ItemID || step != 6 {
		t.Fatalf("expected reset baseline recovery, hit=%+v step=%d", hit, step)
	}
}

func TestLookupDeltaSkipsUnchangedDiskRewrite(t *testing.T) {
	base := newLookupFixture(t, false)
	d := &deltaLookupFixture{lookupFixture: base}
	d.lookup = NewTargetedLookup(d, d.dir, "MiCloud", 8<<20, func() time.Time { return d.now })
	itemA := provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "a", Name: "a.jpg", Path: d.target.TargetPath + "/a.jpg", SHA1: strings.Repeat("b", 40), Size: 10, ETag: "e1", CTag: "c1"}
	d.folder.ChildCount = 1
	step := 0
	d.fn = func(string) (provider.DeltaResult, *provider.Error) {
		step++
		switch step {
		case 1:
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d1", Reset: true, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{itemA}}, nil
		case 2:
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d1", Reset: false, UpdatedAt: d.now.UnixMilli()}, nil
		default:
			return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d2", Reset: false, UpdatedAt: d.now.UnixMilli()}, nil
		}
	}
	res := d.want("targetedMiss")
	cacheFile := deltaCachePath(d.dir, d.q.AlbumID)
	oldTime := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(cacheFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := res.Lease.Refresh(t.Context()); err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if dir, ok := res.Lease.RefreshedDir(); !ok || dir.ItemID != d.folder.ItemID {
		t.Fatalf("expected RefreshedDir populated, got %+v ok=%v", dir, ok)
	}
	st, err := os.Stat(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(oldTime) {
		t.Fatalf("expected unchanged delta to skip disk rewrite, got mtime=%v want=%v", st.ModTime(), oldTime)
	}
	if _, err := d.run(); err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if st2.ModTime().Equal(oldTime) {
		t.Fatal("expected updated deltaLink to persist to disk")
	}
}

func TestLookupDeltaAllowsOwnedPlaceholder(t *testing.T) {
	base := newLookupFixture(t, false)
	d := &deltaLookupFixture{lookupFixture: base}
	d.lookup = NewTargetedLookup(d, d.dir, "MiCloud", 8<<20, func() time.Time { return d.now })
	ph := provider.Item{OK: true, DriveID: "drive", ParentID: "target", ItemID: "ph", Name: d.q.FileName, Path: d.target.TargetPath + "/" + d.q.FileName, Size: 0, ETag: "ep", CTag: "cp"}
	d.folder.ChildCount = 1
	d.fn = func(string) (provider.DeltaResult, *provider.Error) {
		return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d1", Reset: true, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{ph}}, nil
	}
	checked := 0
	plan := &lookupPlan{
		l: d.lookup, q: d.q, binding: func() (Target, AlbumData, error) { return d.target, d.data, nil },
		claims: func() *Claims { return d.idx },
		placeholder: func(_ context.Context, it provider.Item) bool {
			checked++
			return it.ItemID == "ph"
		},
	}
	if plan.prepare() != nil {
		t.Fatal("prepare failed")
	}
	res, err := plan.lookup(t.Context())
	if err != nil || res.Kind != "targetedMiss" || res.Lease == nil || checked != 1 {
		t.Fatalf("expected targetedMiss with owned placeholder via delta, got res=%+v err=%v checked=%d", res, err, checked)
	}
}

func TestLookupDeltaAllowsRecoveredItem(t *testing.T) {
	base := newLookupFixture(t, false)
	d := &deltaLookupFixture{lookupFixture: base}
	d.lookup = NewTargetedLookup(d, d.dir, "MiCloud", 8<<20, func() time.Time { return d.now })
	noSHA := d.file
	noSHA.SHA1 = ""
	d.folder.ChildCount = 1
	d.fn = func(string) (provider.DeltaResult, *provider.Error) {
		return provider.DeltaResult{OK: true, DriveID: "drive", FolderID: "target", FolderPath: d.target.TargetPath, DeltaLink: "d1", Reset: true, UpdatedAt: d.now.UnixMilli(), Items: []provider.Item{noSHA}}, nil
	}
	recovered := d.file
	plan := &lookupPlan{
		l: d.lookup, q: d.q, recovered: &recovered,
		binding: func() (Target, AlbumData, error) { return d.target, d.data, nil },
		claims:  func() *Claims { return d.idx },
	}
	if plan.prepare() != nil {
		t.Fatal("prepare failed")
	}
	res, err := plan.lookup(t.Context())
	if err != nil || res.Kind != "verifiedHit" || res.Hit.ItemID != d.file.ItemID {
		t.Fatalf("expected verifiedHit for recovered item via delta, got res=%+v err=%v", res, err)
	}
}
