package gallery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

// ErrDedupUnavailable means there is no safe negative proof. It is never
// permission to fall back to an upload or to a wider scan.
var ErrDedupUnavailable = errors.New("DEDUP_UNAVAILABLE")

// RootPin is independent of the album map and of all provider observations.
type RootPin struct {
	DriveID  string `json:"driveId"`
	FolderID string `json:"folderId"`
}

func ReadSteadyRoot(dir string) (RootPin, error) {
	if entry, e := os.Lstat(dir); e != nil || !entry.IsDir() || !filepath.IsAbs(dir) {
		return RootPin{}, ErrDedupUnavailable
	}
	file := filepath.Join(dir, "gallery-steady-root.json")
	st, err := os.Lstat(file)
	if err != nil || st.Mode() != 0600 {
		return RootPin{}, ErrDedupUnavailable
	}
	raw, err := config.ReadPrivateFile(file, 8192)
	after, statErr := os.Lstat(file)
	if err != nil || statErr != nil || !os.SameFile(st, after) || after.Mode() != 0600 ||
		int64(len(raw)) != st.Size() || st.Size() != after.Size() || st.ModTime() != after.ModTime() {
		return RootPin{}, ErrDedupUnavailable
	}
	v, err := ParseUniqueJSON(raw)
	row, ok := v.(map[string]any)
	drive, _ := row["driveId"].(string)
	folder, _ := row["folderId"].(string)
	if err != nil || !ok || len(row) != 2 || !validProviderID(drive) || !validProviderID(folder) {
		return RootPin{}, ErrDedupUnavailable
	}
	return RootPin{DriveID: drive, FolderID: folder}, nil
}

// Reservation blocks a folded name and, when supplied, an ID or content key.
type Reservation struct {
	AlbumID, FileName, SHA1, ClaimID string
	Size                             int64
}

type lookupName struct{ album, name string }
type lookupContent struct {
	sha  string
	size int64
}
type lookupClaim struct {
	album, file, owner, published  string
	active, tombstone, blob, reuse bool
	content                        lookupContent
}

// Claims is immutable. Reuse exactly one index per canonical state revision.
// A present nil entry is a conflict, not a miss. In particular, adding a
// second claimant must never erase a tombstone or a pending reservation.
type Claims struct {
	content map[lookupContent]*lookupClaim
	named   map[lookupName]*lookupClaim
	owner   map[string]*lookupClaim
	blocked map[string]bool
}

func lookupAdd[K comparable](m map[K]*lookupClaim, k K, c *lookupClaim) {
	if _, exists := m[k]; exists {
		c = nil
	}
	m[k] = c
}

func BuildSteadyClaims(state *State, reservations []Reservation) (*Claims, error) {
	return buildClaims(state, reservations, false)
}

// BuildScopedClaims quarantines individual albums whose historical rows have
// unnormalizable names or incomplete active metadata instead of disabling
// lookups across unrelated healthy albums. Structural corruption still fails
// globally, and quarantined albums fail closed for all writes.
func BuildScopedClaims(state *State, reservations []Reservation) (*Claims, error) {
	return buildClaims(state, reservations, true)
}

func buildClaims(state *State, reservations []Reservation, scopeByAlbum bool) (*Claims, error) {
	if state == nil || state.Items == nil {
		return nil, ErrDedupUnavailable
	}
	index := &Claims{
		content: make(map[lookupContent]*lookupClaim),
		named:   make(map[lookupName]*lookupClaim),
		owner:   make(map[string]*lookupClaim),
		blocked: make(map[string]bool),
	}
	for _, row := range state.Items {
		if row == nil {
			return nil, ErrDedupUnavailable
		}
		album := text(row["groupId"])
		if row["groupId"] == nil {
			album = text(row["albumId"])
		}
		file := row["fileName"]
		if file == nil {
			file = row["file_name"]
		}
		name, _ := file.(string)
		published, _ := row["_cloudpierItemId"].(string)
		owner := published
		if row["_cloudpierItemId"] == nil {
			owner, _ = row["claimId"].(string)
		}
		if row["albumId"] != nil && text(row["albumId"]) != album ||
			row["file_name"] != nil && row["file_name"] != name ||
			row["claimId"] != nil && row["claimId"] != owner ||
			(row["_cloudpierItemId"] != nil || row["claimId"] != nil) && !validProviderID(owner) {
			return nil, ErrDedupUnavailable
		}
		nameOK := file == nil || validClaimName(name)
		if !nameOK {
			if !scopeByAlbum || album == "" {
				return nil, ErrDedupUnavailable
			}
			index.blocked[album] = true
		}
		c := &lookupClaim{album: album, file: name, owner: owner, published: published,
			reuse: has(row, "_cloudpierReuse"), blob: truthy(row["_fileId"])}
		if !privateRecord(row) && album != "1000" {
			c.active = row["status"] == "custom"
			c.tombstone = row["status"] == "deleted" || row["status"] == "purged"
		}
		if owner != "" {
			lookupAdd(index.owner, owner, c)
		}
		if album != "" && name != "" && nameOK {
			lookupAdd(index.named, lookupName{album, fold(name)}, c)
		}
		sha, size := strings.ToLower(text(row["sha1"])), number(row["size"])
		if c.active && (!validSHA1(sha) || size <= 0 || album == "" || name == "") {
			if !scopeByAlbum || album == "" {
				return nil, ErrDedupUnavailable
			}
			index.blocked[album] = true
		}
		if validSHA1(sha) {
			if size < 0 {
				return nil, ErrDedupUnavailable
			}
			c.content = lookupContent{sha, size}
			lookupAdd(index.content, c.content, c)
		}
	}
	for _, r := range reservations {
		if !validID(r.AlbumID) || !safeSegment(r.FileName) {
			return nil, ErrDedupUnavailable
		}
		index.named[lookupName{r.AlbumID, fold(r.FileName)}] = nil
		if r.ClaimID != "" {
			if !validProviderID(r.ClaimID) {
				return nil, ErrDedupUnavailable
			}
			index.owner[r.ClaimID] = nil
		}
		if r.SHA1 != "" || r.Size != 0 {
			if !validSHA1(r.SHA1) || r.SHA1 != strings.ToLower(r.SHA1) || r.Size <= 0 {
				return nil, ErrDedupUnavailable
			}
			index.content[lookupContent{r.SHA1, r.Size}] = nil
		}
	}
	return index, nil
}

// LookupResult distinguishes evidence from authority. Only a registered
// verifiedHit can be acknowledged. localHit blocks, but never authorizes reuse.
// Only a targetedMiss or targetedAbsent carries a lease.
type LookupResult struct {
	Kind                    string
	Hit                     provider.Item
	Registered, AllowCreate bool
	DriveID, RootFolderID   string
	Lease                   *Lease
}

// TargetedLookup is shared by all admissions for a gallery. Revision identity
// prevents a later identical listing from resurrecting revoked evidence.
type TargetedLookup struct {
	provider     provider.StorageProvider
	boot         RootPin
	disabled     bool
	dir, root    string
	maxFileBytes int64
	now          func() time.Time
	mu           sync.Mutex
	revisions    map[string]*lookupRevision
	deltas       map[string]*folderDeltaCache
}

type folderDeltaCache struct {
	driveID   string
	folderID  string
	path      string
	deltaLink string
	items     map[string]provider.Item
	saved     bool
}

const (
	deltaLimit          = 999
	deltaMaxCachedDirs  = 64
	deltaMaxItemsPerDir = 50000
	baselineDeadline    = 180 * time.Second
)

func (l *TargetedLookup) getDelta(album, driveID, folderID, folderPath string) (string, map[string]provider.Item, bool) {
	l.mu.Lock()
	c := l.deltas[album]
	if c != nil && c.driveID == driveID && c.folderID == folderID && c.path == folderPath && c.deltaLink != "" {
		link, items, saved := c.deltaLink, maps.Clone(c.items), c.saved
		l.mu.Unlock()
		return link, items, saved
	}
	l.mu.Unlock()
	if disk := loadDeltaDisk(l.dir, album, driveID, folderID, folderPath); disk != nil {
		disk.saved = true
		l.mu.Lock()
		if l.deltas == nil {
			l.deltas = make(map[string]*folderDeltaCache)
		}
		if len(l.deltas) >= deltaMaxCachedDirs && l.deltas[album] == nil {
			clear(l.deltas)
		}
		l.deltas[album] = disk
		link, items := disk.deltaLink, maps.Clone(disk.items)
		l.mu.Unlock()
		return link, items, true
	}
	return "", nil, false
}

func (l *TargetedLookup) setDelta(album string, c *folderDeltaCache) {
	saved := saveDeltaDisk(l.dir, album, c)
	c.saved = saved
	l.mu.Lock()
	if l.deltas == nil {
		l.deltas = make(map[string]*folderDeltaCache)
	}
	if len(l.deltas) >= deltaMaxCachedDirs && l.deltas[album] == nil {
		clear(l.deltas)
	}
	l.deltas[album] = c
	l.mu.Unlock()
}

func (l *TargetedLookup) clearDelta(album string) {
	l.mu.Lock()
	delete(l.deltas, album)
	l.mu.Unlock()
	removeDeltaDisk(l.dir, album)
}

type lookupRevision struct{ sum [sha256.Size]byte }

func NewTargetedLookup(p provider.StorageProvider, dir, appRoot string, maxFileBytes int64, now func() time.Time) *TargetedLookup {
	if now == nil {
		now = time.Now
	}
	if appRoot == "" {
		appRoot = "MiCloud"
	}
	if maxFileBytes == 0 {
		maxFileBytes = config.DefaultMaxFile
	}
	root, err := ReadSteadyRoot(dir)
	return &TargetedLookup{boot: root, disabled: err != nil, provider: p, dir: dir, root: appRoot + "/gallery/albums", maxFileBytes: maxFileBytes,
		now: now, revisions: make(map[string]*lookupRevision)}
}

// A missing or changed independent pin revokes this instance. Restoring
// the old file cannot resurrect a capability minted against a different root.
func (l *TargetedLookup) currentRoot() (RootPin, error) {
	root, err := ReadSteadyRoot(l.dir)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil || l.disabled || root != l.boot {
		l.disabled = true
		clear(l.revisions)
		clear(l.deltas)
		return RootPin{}, ErrDedupUnavailable
	}
	return root, nil
}

func (l *TargetedLookup) revoke(album string) {
	l.mu.Lock()
	delete(l.revisions, album)
	l.mu.Unlock()
}

// lookupPlan holds a detached snapshot. No provider calls or user callbacks
// run under the shared revision lock.
type lookupPlan struct {
	l          *TargetedLookup
	q          Query
	recovered  *provider.Item // exact readback for this operation only
	rejectSHA1 string         // operator reuse also requires absence of the original content
	binding    func() (Target, AlbumData, error)
	claims     func() *Claims
	index      *Claims
	root       RootPin
	target     Target
	data       AlbumData
	local      *lookupClaim
	pin        PublishedPin
	folders    map[string]string // folder ID -> display name, including root
	pins       map[string]string // item ID -> published key

	placeholder func(context.Context, provider.Item) bool // active stream resume only
}

func (p *lookupPlan) prepare() error {
	l, q := p.l, p.q
	if p.binding == nil || p.claims == nil || l.provider == nil || l.dir == "" ||
		!validAlbumID(q.AlbumID) || !safeSegment(q.FileName) || !validSHA1(q.SHA1) ||
		q.SHA1 != strings.ToLower(q.SHA1) || q.Size <= 0 || q.Size > l.maxFileBytes ||
		l.maxFileBytes > config.HardMaxFile || !validAlbumPath(q.AlbumLocalFile) {
		return ErrDedupUnavailable
	}
	for _, part := range strings.Split(l.root, "/") {
		if !safeSegment(part) {
			return ErrDedupUnavailable
		}
	}
	idx := p.claims()
	if idx == nil || idx.content == nil || idx.named == nil || idx.owner == nil || idx.blocked[q.AlbumID] {
		return ErrDedupUnavailable
	}
	local, claimed := idx.content[lookupContent{q.SHA1, q.Size}]
	named, exists := idx.named[lookupName{q.AlbumID, fold(q.FileName)}]
	if claimed && local == nil || exists && (named == nil || named != local || named.file != q.FileName) ||
		local != nil && (!local.active || local.owner != "" && idx.owner[local.owner] != local) {
		return ErrDedupUnavailable
	}
	root, err := l.currentRoot()
	if err != nil {
		return err
	}
	t, data, err := p.binding()
	if err != nil || !foldable(t.AlbumLocalFile) || fold(t.AlbumLocalFile) != fold(q.AlbumLocalFile) ||
		!safeSegment(t.DisplayName) || t.TargetPath != l.root+"/"+t.DisplayName ||
		len(utf16.Encode([]rune(t.TargetPath+"/"+q.FileName))) > 400 ||
		!validAlbumData(data) {
		return ErrDedupUnavailable
	}
	if bound, ok := data.Albums[q.AlbumID]; ok {
		if bound.FolderID != t.FolderID || bound.DriveID != t.DriveID || bound.DisplayName != t.DisplayName {
			return ErrDedupUnavailable
		}
	} else if t.FolderID != "" || t.DriveID != "" {
		return ErrDedupUnavailable
	}
	p.folders = map[string]string{root.FolderID: "albums"}
	for album, a := range data.Albums {
		if a.DriveID != root.DriveID || a.FolderID == root.FolderID ||
			album != q.AlbumID && fold(a.DisplayName) == fold(t.DisplayName) {
			return ErrDedupUnavailable
		}
		p.folders[a.FolderID] = a.DisplayName
	}
	for id := range p.folders {
		if _, exists := idx.owner[id]; exists {
			return ErrDedupUnavailable
		}
	}
	p.pins = make(map[string]string)
	for key, pin := range data.Published {
		if pin.ID == root.FolderID {
			return ErrDedupUnavailable
		}
		p.pins[pin.ID] = key
	}
	data.Albums, data.Published = maps.Clone(data.Albums), maps.Clone(data.Published)
	p.index, p.local, p.root, p.target, p.data = idx, local, root, t, data
	p.pin = data.Published[receiptKey(q)]
	return nil
}

func (p *lookupPlan) unchanged(t Target, data AlbumData) bool {
	root, err := p.l.currentRoot()
	if err != nil || root != p.root {
		return false
	}
	now, current, err := p.binding()
	return err == nil && now == t && current.Version == data.Version &&
		current.Albums != nil && current.Published != nil &&
		maps.Equal(current.Albums, data.Albums) && maps.Equal(current.Published, data.Published) &&
		p.claims() == p.index
}

const (
	lookupDeadline = 45 * time.Second
	lookupLifetime = 90 * time.Second
	lookupLimit    = 199
	lookupMaxPages = 50
)

type lookupEvidence struct {
	start time.Time
	hit   provider.Item
	dir   provider.Item
	sum   [sha256.Size]byte
	ids   map[string]bool
}

// Lookup only probes a bound folder, or its independently pinned parent on
// the provider's exact album_absent response. It never creates anything.
func (l *TargetedLookup) Lookup(ctx context.Context, q Query, binding func() (Target, AlbumData, error), claims func() *Claims) (out LookupResult, err error) {
	p := &lookupPlan{l: l, q: q, binding: binding, claims: claims}
	if ctx.Err() != nil || p.prepare() != nil {
		l.revoke(q.AlbumID)
		return LookupResult{}, ErrDedupUnavailable
	}
	return p.lookup(ctx)
}

func (p *lookupPlan) lookup(ctx context.Context) (out LookupResult, err error) {
	l, q := p.l, p.q
	defer func() {
		if out.Lease == nil {
			l.revoke(q.AlbumID)
		}
	}()
	out.DriveID, out.RootFolderID = p.root.DriveID, p.root.FolderID
	if c := p.local; c != nil && (c.blob || c.album != q.AlbumID || c.file != q.FileName) {
		out.Kind = "localHit"
		return out, nil
	}
	l.mu.Lock()
	before := l.revisions[q.AlbumID]
	if before == nil {
		before = &lookupRevision{}
		l.revisions[q.AlbumID] = before
	}
	l.mu.Unlock()
	first, err := p.run(ctx)
	if err != nil {
		return LookupResult{}, err
	}
	if first.hit.ItemID != "" {
		out.Kind, out.Hit, out.Registered = "verifiedHit", first.hit, p.pin.ID != ""
		return out, nil
	}
	l.mu.Lock()
	rev := l.revisions[q.AlbumID]
	if rev == nil || rev != before && rev.sum != first.sum {
		l.mu.Unlock()
		return LookupResult{}, ErrDedupUnavailable
	}
	if rev.sum != first.sum {
		rev = &lookupRevision{sum: first.sum}
		l.revisions[q.AlbumID] = rev
	}
	l.mu.Unlock()
	lease := &Lease{&lookupLeaseState{plan: p, rev: rev, first: first}}
	if err = lease.Check(); err != nil {
		return LookupResult{}, err
	}
	out.Lease, out.Kind = lease, "targetedMiss"
	if p.target.FolderID == "" {
		out.Kind, out.AllowCreate = "targetedAbsent", true
	}
	return out, nil
}

func deltaLister(p provider.StorageProvider) provider.DeltaFolderLister {
	dl, ok := p.(provider.DeltaFolderLister)
	if !ok {
		return nil
	}
	if cap, ok := p.(interface{ SupportsDeltaFolder() bool }); ok && !cap.SupportsDeltaFolder() {
		return nil
	}
	return dl
}

func (p *lookupPlan) run(ctx context.Context) (lookupEvidence, error) {
	deadline := lookupDeadline
	if p.target.FolderID != "" {
		if deltaLister(p.l.provider) != nil {
			if link, _, _ := p.l.getDelta(p.q.AlbumID, p.target.DriveID, p.target.FolderID, p.target.TargetPath); link == "" {
				deadline = baselineDeadline
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	e := lookupEvidence{start: p.l.now()}
	if ctx.Err() != nil {
		return lookupEvidence{}, ErrDedupUnavailable
	}
	if p.scan(ctx, &e) != nil {
		return lookupEvidence{}, ErrDedupUnavailable
	}
	if !p.unchanged(p.target, p.data) {
		return lookupEvidence{}, ErrDedupUnavailable
	}
	if age := p.l.now().Sub(e.start); ctx.Err() != nil || age < 0 || age >= deadline {
		return lookupEvidence{}, ErrDedupUnavailable
	}
	return e, nil
}

// A retained tombstone still proves the digest of its exact published
// version for a directory scan. It never grants a hit: prepare rejects
// inactive claims and scan rejects any match with an existing owner.
func (p *lookupPlan) receiptSHA1(it provider.Item) string {
	id := it.ItemID
	if r := p.recovered; r != nil && id == r.ItemID && it.ETag == r.ETag && it.CTag == r.CTag && streamMatches(it, makeUploadPin(p.q, p.target)) {
		return r.SHA1
	}
	c := p.index.owner[id]
	key := p.pins[id]
	pin := p.data.Published[key]
	if c == nil || (!c.active && !c.tombstone) || c.blob || c.reuse || c.published != id || c.album != p.q.AlbumID || c.file != it.Name ||
		c.content.size != it.Size || p.index.content[c.content] != c || p.index.named[lookupName{c.album, fold(c.file)}] != c ||
		key == "" || pin.ID != id || pin.AlbumID != c.album || pin.ETag != it.ETag || pin.CTag != it.CTag ||
		it.DriveID != p.target.DriveID || it.ParentID != p.target.FolderID ||
		key != receiptKey(Query{AlbumID: c.album, FileName: c.file, SHA1: c.content.sha, Size: it.Size}) {
		return ""
	}
	return c.content.sha
}

func (p *lookupPlan) statHit(ctx context.Context, id string) (provider.Item, error) {
	t, q := p.target, p.q
	it, err := p.l.provider.StatByID(ctx, id)
	if err == nil && it.SHA1 == "" {
		it.SHA1, it.SHA1Source = p.receiptSHA1(it), "receipt"
	}
	if err != nil || !it.OK || it.IsFolder || it.ItemID != id || it.DriveID != t.DriveID ||
		it.ParentID != t.FolderID || it.Name != q.FileName || it.Path != t.TargetPath+"/"+q.FileName ||
		it.Size != q.Size || it.SHA1 != q.SHA1 || !validTag(it.ETag) || !validTag(it.CTag) ||
		p.pin.ID != "" && (id != p.pin.ID || p.pin.CTag != it.CTag || p.pin.AlbumID != q.AlbumID) {
		return provider.Item{}, ErrDedupUnavailable
	}
	return it, nil
}

func (p *lookupPlan) directory(ctx context.Context) (provider.Item, error) {
	t, root := p.target, p.root
	dir, err := p.l.provider.ResolveFolder(ctx, provider.FolderRequest{
		DriveID: root.DriveID, TargetParentID: t.FolderID, TargetPath: t.TargetPath,
	})
	id, folder := t.FolderID, t.TargetPath
	if id == "" {
		if err == nil || err.Status != 404 || err.Code != "album_absent" || p.pin.ID != "" || ctx.Err() != nil {
			return provider.Item{}, ErrDedupUnavailable
		}
		id, folder = root.FolderID, p.l.root
		dir, err = p.l.provider.StatByID(ctx, id)
	} else if dir.ParentID != root.FolderID || dir.FolderID != id {
		return provider.Item{}, ErrDedupUnavailable
	}
	if err != nil {
		return provider.Item{}, ErrDedupUnavailable
	}
	if !dir.OK || !dir.IsFolder || dir.ItemID != id || dir.DriveID != root.DriveID ||
		dir.FolderID != "" && dir.FolderID != id || dir.Path != folder || dir.Name != path.Base(folder) ||
		!validProviderID(dir.ParentID) || dir.ParentID == id || !validTag(dir.ETag) ||
		dir.CTag != "" && !validTag(dir.CTag) {
		return provider.Item{}, ErrDedupUnavailable
	}
	return dir, nil
}

func (p *lookupPlan) scan(ctx context.Context, e *lookupEvidence) error {
	if p.local != nil {
		if p.target.FolderID == "" || p.pin.ID == "" || p.local.published != p.pin.ID {
			return ErrDedupUnavailable
		}
		var err error
		e.hit, err = p.statHit(ctx, p.pin.ID)
		if err != nil {
		}
		return err
	}
	dir, err := p.directory(ctx)
	if err != nil {
		return err
	}
	e.dir = dir
	if dl := deltaLister(p.l.provider); dl != nil && p.target.FolderID != "" {
		return p.scanDelta(ctx, dl, dir, e)
	}
	q, absent := p.q, p.target.FolderID == ""
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	if enc.Encode(dir) != nil {
		return ErrDedupUnavailable
	}
	names, hashes, cursors := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	e.ids = make(map[string]bool)
	var match provider.Item
	opts := provider.ListOptions{FolderPath: dir.Path, Limit: lookupLimit, Refresh: true}
	budget := 32 << 20
	for pageNo := 0; ; pageNo++ {
		if pageNo >= lookupMaxPages || ctx.Err() != nil {
			if ctx.Err() != nil {
			} else {
			}
			return ErrDedupUnavailable
		}
		start := p.l.now().UnixMilli()
		page, failure := p.l.provider.ListPage(ctx, opts)
		if failure != nil {
			return ErrDedupUnavailable
		}
		if !page.OK || !page.Complete || page.Folder != dir.Path ||
			page.DriveID != dir.DriveID || page.FolderID != dir.ItemID ||
			page.ParentID != "" && page.ParentID != dir.ItemID ||
			page.RequestCursor != opts.Cursor || page.Limit != 0 && page.Limit != opts.Limit ||
			page.UpdatedAt < start || page.UpdatedAt > p.l.now().UnixMilli() ||
			len(page.Items) > lookupLimit || page.HasMore != (page.Cursor != "") ||
			page.HasMore && (absent || len(page.Items) == 0 || len(page.Cursor) > 4096 || cursors[page.Cursor]) {
			return ErrDedupUnavailable
		}
		for _, c := range page.Cursor {
			if c < '!' || c > '~' {
				return ErrDedupUnavailable
			}
		}
		raw, err := json.Marshal(page)
		if err != nil || len(raw) > 2<<20 || len(raw) > budget {
			return ErrDedupUnavailable
		}
		budget -= len(raw)
		for _, item := range page.Items {
			id, name := item.ItemID, fold(item.Name)
			wantPath := dir.Path + "/" + item.Name
			if !item.OK || !validProviderID(id) || id == dir.ItemID || id == p.root.FolderID || e.ids[id] ||
				!safeSegment(item.Name) || names[name] || !validTag(item.ETag) ||
				(!item.IsFolder || item.CTag != "") && !validTag(item.CTag) ||
				item.DriveID != dir.DriveID || item.ParentID != dir.ItemID ||
				item.Path != "" && item.Path != wantPath && item.Path != "/"+wantPath || enc.Encode(item) != nil {
				return ErrDedupUnavailable
			}
			names[name], e.ids[id] = true, true
			_, owned := p.index.owner[id]
			key := p.pins[id]
			if absent {
				if name == fold(p.target.DisplayName) || owned || key != "" ||
					p.folders[id] != "" && (!item.IsFolder || p.folders[id] != item.Name) {
					return ErrDedupUnavailable
				}
				continue
			}
			if p.folders[id] != "" {
				return ErrDedupUnavailable
			}
			if item.IsFolder {
				if name == fold(q.FileName) || key != "" {
					return ErrDedupUnavailable
				}
				continue // never descend
			}
			sha := item.SHA1
			if sha == "" && (key != "" || p.recovered != nil && id == p.recovered.ItemID) {
				sha = p.receiptSHA1(item)
				if sha == "" {
					return ErrDedupUnavailable
				}
			}
			if item.Size < 0 {
				return ErrDedupUnavailable
			}
			if sha == "" && item.Size == q.Size {
				return ErrDedupUnavailable
			}
			if p.rejectSHA1 != "" && sha == p.rejectSHA1 {
				return ErrDedupUnavailable
			}
			if sha != "" {
				if !validSHA1(sha) || sha != strings.ToLower(sha) {
					return ErrDedupUnavailable
				}
				// Unrelated pre-existing duplicate files (sha != q.SHA1) are
				// common in real albums; fail closed only when the duplicate
				// affects the target digest itself (checked below via match).
				if hashes[sha] && sha == q.SHA1 {
					return ErrDedupUnavailable
				}
			}
			if sha != "" {
				hashes[sha] = true
			}
			if key != "" {
				pin := p.data.Published[key]
				if pin.AlbumID != q.AlbumID || pin.CTag != item.CTag ||
					key != receiptKey(Query{AlbumID: q.AlbumID, FileName: item.Name, SHA1: sha, Size: item.Size}) {
					return ErrDedupUnavailable
				}
			}
			// Keep the placeholder in the evidence hash, ID/name sets and
			// child count. Recheck its operation pin on lease refresh too.
			if p.placeholder != nil && !owned && key == "" && item.Name == q.FileName && item.Size == 0 &&
				sha != q.SHA1 && p.placeholder(ctx, item) {
				continue
			}
			// Keep the placeholder in the evidence hash, ID/name sets and
			// child count. Recheck its operation pin on lease refresh too.
			if p.placeholder != nil && !owned && key == "" && item.Name == q.FileName && item.Size == 0 &&
				sha != q.SHA1 && p.placeholder(ctx, item) {
				continue
			}
			if name == fold(q.FileName) || sha == q.SHA1 {
				if match.ItemID != "" || owned || item.Name != q.FileName || item.Size != q.Size || sha != q.SHA1 {
					return ErrDedupUnavailable
				}
				match = item
			}
		}
		if !page.HasMore {
			break
		}
		cursors[page.Cursor] = true
		opts.Cursor, opts.Refresh = page.Cursor, false
	}
	// WebDAV's Depth:0 stat omits child counts. A complete positive
	// listing can corroborate a receipt-bound readback in that case;
	// never relax the count check for a negative lease or ordinary dedup.
	confirmedDAV := dir.DriveID == "webdav" && dir.ChildCount == 0 &&
		p.recovered != nil && match.ItemID == p.recovered.ItemID
	if dir.ChildCount != len(e.ids) && !confirmedDAV {
		return ErrDedupUnavailable
	}
	if absent {
		for _, a := range p.data.Albums {
			if !e.ids[a.FolderID] {
				return ErrDedupUnavailable
			}
		}
	} else {
		for _, pin := range p.data.Published {
			if pin.AlbumID == q.AlbumID && !e.ids[pin.ID] {
				return ErrDedupUnavailable
			}
		}
	}
	// A prefix match cannot authorize reuse: only stat once every page and
	// every durable receipt has been accounted for.
	if match.ItemID != "" {
		hit, err := p.statHit(ctx, match.ItemID)
		if err != nil || hit.ETag != match.ETag || hit.CTag != match.CTag {
			return ErrDedupUnavailable
		}
		e.hit = hit
	} else if p.pin.ID != "" {
		return ErrDedupUnavailable
	}
	copy(e.sum[:], hash.Sum(nil))
	return nil
}

func (p *lookupPlan) scanDelta(ctx context.Context, dl provider.DeltaFolderLister, dir provider.Item, e *lookupEvidence) error {
	q := p.q
	req := provider.FolderRequest{DriveID: dir.DriveID, TargetParentID: dir.ItemID, TargetPath: dir.Path}
	prevLink, prevItems, prevSaved := p.l.getDelta(q.AlbumID, dir.DriveID, dir.ItemID, dir.Path)
	for attempt := 0; attempt < 2; attempt++ {
		start := p.l.now().UnixMilli()
		delta, failure := dl.DeltaFolder(ctx, req, prevLink, deltaLimit)
		if failure != nil {
			p.l.clearDelta(q.AlbumID)
			if failure.Status == 501 && failure.Code == "unsupported" {
			} else {
			}
			return ErrDedupUnavailable
		}
		if !delta.OK || delta.DriveID != dir.DriveID || delta.FolderID != dir.ItemID || delta.FolderPath != dir.Path ||
			delta.DeltaLink == "" || delta.UpdatedAt < start || delta.UpdatedAt > p.l.now().UnixMilli() {
			p.l.clearDelta(q.AlbumID)
			return ErrDedupUnavailable
		}
		merged := prevItems
		if delta.Reset || merged == nil {
			merged = make(map[string]provider.Item, len(delta.Items))
		} else {
			for _, id := range delta.DeletedIDs {
				delete(merged, id)
			}
		}
		for _, item := range delta.Items {
			if len(merged) >= deltaMaxItemsPerDir {
				if _, exists := merged[item.ItemID]; !exists {
					p.l.clearDelta(q.AlbumID)
					return ErrDedupUnavailable
				}
			}
			merged[item.ItemID] = item
		}
		// If an incremental checkpoint drifts from Graph's childCount, do one
		// fresh baseline reset before failing closed.
		if dir.ChildCount != len(merged) {
			if !delta.Reset && attempt == 0 {
				p.l.clearDelta(q.AlbumID)
				prevLink, prevItems, prevSaved = "", nil, false
				continue
			}
			p.l.clearDelta(q.AlbumID)
			return ErrDedupUnavailable
		}
		match, err := p.verifyChildren(ctx, dir, merged, e)
		if err != nil {
			p.l.clearDelta(q.AlbumID)
			return err
		}
		if delta.Reset || prevItems == nil || !prevSaved || len(delta.Items) > 0 || len(delta.DeletedIDs) > 0 || delta.DeltaLink != prevLink {
			p.l.setDelta(q.AlbumID, &folderDeltaCache{
				driveID:   dir.DriveID,
				folderID:  dir.ItemID,
				path:      dir.Path,
				deltaLink: delta.DeltaLink,
				items:     merged,
			})
		}
		if match.ItemID != "" {
			hit, err := p.statHit(ctx, match.ItemID)
			if err != nil || hit.ETag != match.ETag || hit.CTag != match.CTag {
				p.l.clearDelta(q.AlbumID)
				return ErrDedupUnavailable
			}
			e.hit = hit
		} else if p.pin.ID != "" {
			p.l.clearDelta(q.AlbumID)
			return ErrDedupUnavailable
		}
		return nil
	}
	p.l.clearDelta(q.AlbumID)
	return ErrDedupUnavailable
}

func (p *lookupPlan) verifyChildren(ctx context.Context, dir provider.Item, items map[string]provider.Item, e *lookupEvidence) (provider.Item, error) {
	q := p.q
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	if enc.Encode(dir) != nil {
		return provider.Item{}, ErrDedupUnavailable
	}
	keys := make([]string, 0, len(items))
	for id := range items {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	names, hashes := make(map[string]bool, len(keys)), make(map[string]bool, len(keys))
	e.ids = make(map[string]bool, len(keys))
	var match provider.Item
	for _, mapID := range keys {
		item := items[mapID]
		id, name := item.ItemID, fold(item.Name)
		wantPath := dir.Path + "/" + item.Name
		if !item.OK || id != mapID || !validProviderID(id) || id == dir.ItemID || id == p.root.FolderID || e.ids[id] ||
			!safeSegment(item.Name) || names[name] || !validTag(item.ETag) ||
			(!item.IsFolder || item.CTag != "") && !validTag(item.CTag) ||
			item.DriveID != dir.DriveID || item.ParentID != dir.ItemID ||
			item.Path != "" && item.Path != wantPath && item.Path != "/"+wantPath || enc.Encode(item) != nil {
			return provider.Item{}, ErrDedupUnavailable
		}
		names[name], e.ids[id] = true, true
		_, owned := p.index.owner[id]
		key := p.pins[id]
		if p.folders[id] != "" {
			return provider.Item{}, ErrDedupUnavailable
		}
		if item.IsFolder {
			if name == fold(q.FileName) || key != "" {
				return provider.Item{}, ErrDedupUnavailable
			}
			continue
		}
		sha := item.SHA1
		if sha == "" && (key != "" || p.recovered != nil && id == p.recovered.ItemID) {
			sha = p.receiptSHA1(item)
			if sha == "" {
				return provider.Item{}, ErrDedupUnavailable
			}
		}
		if item.Size < 0 {
			return provider.Item{}, ErrDedupUnavailable
		}
		if sha == "" && item.Size == q.Size {
			return provider.Item{}, ErrDedupUnavailable
		}
		if p.rejectSHA1 != "" && sha == p.rejectSHA1 {
			return provider.Item{}, ErrDedupUnavailable
		}
		if sha != "" {
			if !validSHA1(sha) || sha != strings.ToLower(sha) {
				return provider.Item{}, ErrDedupUnavailable
			}
			if hashes[sha] && sha == q.SHA1 {
				return provider.Item{}, ErrDedupUnavailable
			}
			hashes[sha] = true
		}
		if key != "" {
			pin := p.data.Published[key]
			if pin.AlbumID != q.AlbumID || pin.CTag != item.CTag ||
				key != receiptKey(Query{AlbumID: q.AlbumID, FileName: item.Name, SHA1: sha, Size: item.Size}) {
				return provider.Item{}, ErrDedupUnavailable
			}
		}
		// Keep the placeholder in the evidence hash, ID/name sets and
		// child count. Recheck its operation pin on lease refresh too.
		if p.placeholder != nil && !owned && key == "" && item.Name == q.FileName && item.Size == 0 &&
			sha != q.SHA1 && p.placeholder(ctx, item) {
			continue
		}
		if name == fold(q.FileName) || sha == q.SHA1 {
			if match.ItemID != "" || owned || item.Name != q.FileName || item.Size != q.Size || sha != q.SHA1 {
				return provider.Item{}, ErrDedupUnavailable
			}
			match = item
		}
	}
	for _, pin := range p.data.Published {
		if pin.AlbumID == q.AlbumID && !e.ids[pin.ID] {
			return provider.Item{}, ErrDedupUnavailable
		}
	}
	copy(e.sum[:], hash.Sum(nil))
	return match, nil
}

// Lease is a short-lived negative proof. Refresh replays the same scan and
// never extends the original deadline. Errors and consumption are sticky.
// Copies share the same revocation and consumption state.
type Lease struct{ *lookupLeaseState }

type lookupLeaseState struct {
	mu                             sync.Mutex
	plan                           *lookupPlan
	rev                            *lookupRevision
	first                          lookupEvidence
	refreshedDir                   provider.Item
	revoked, refreshing, refreshed bool
}

func (s *Lease) live() bool {
	if s.revoked || s.refreshing || s.plan == nil {
		return false
	}
	l := s.plan.l
	age := l.now().Sub(s.first.start)
	l.mu.Lock()
	defer l.mu.Unlock()
	return age >= 0 && age < lookupLifetime && l.revisions[s.plan.q.AlbumID] == s.rev
}

func (s *Lease) check() error {
	if !s.live() || !s.plan.unchanged(s.plan.target, s.plan.data) || !s.live() {
		s.revoked = true
		return ErrDedupUnavailable
	}
	return nil
}

func (s *Lease) Check() error {
	if s == nil || s.lookupLeaseState == nil {
		return ErrDedupUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.check()
}

func (s *Lease) Refresh(ctx context.Context) error {
	if s == nil || s.lookupLeaseState == nil {
		return ErrDedupUnavailable
	}
	s.mu.Lock()
	if err := s.check(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.refreshing = true
	s.mu.Unlock()
	current, err := s.plan.run(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshing = false
	if err != nil || current.hit.ItemID != "" || current.sum != s.rev.sum || s.check() != nil {
		s.revoked = true
		s.plan.l.revoke(s.plan.q.AlbumID)
		return ErrDedupUnavailable
	}
	s.refreshed = true
	s.refreshedDir = current.dir
	return nil
}

// RefreshedDir returns the bound directory verified during Refresh so commit
// does not repeat an identical ResolveFolder round trip.
func (s *Lease) RefreshedDir() (provider.Item, bool) {
	if s == nil || s.lookupLeaseState == nil {
		return provider.Item{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.refreshed || !s.live() || s.refreshedDir.ItemID == "" {
		return provider.Item{}, false
	}
	return s.refreshedDir, true
}

// Validate even before persisting an unbound target. Consume repeats this
// check after the compare-and-replace and spends the lease exactly once.
func (s *Lease) freshFolder(id string) bool {
	p := s.plan
	_, owned := p.index.owner[id]
	return !owned && validProviderID(id) && !s.first.ids[id] && p.folders[id] == "" && p.pins[id] == ""
}

// Consume permits only the original binding or the single new folder pin
// authorized by a refreshed, one-page parent vacancy proof.
func (s *Lease) Consume(resolved Target) error {
	if s == nil || s.lookupLeaseState == nil {
		return ErrDedupUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.revoked = true }()
	if !s.refreshed || !s.live() {
		return ErrDedupUnavailable
	}
	p := s.plan
	t, data := p.target, p.data
	if t.FolderID == "" {
		id := resolved.FolderID
		if !s.freshFolder(id) {
			return ErrDedupUnavailable
		}
		t.DriveID, t.FolderID = p.root.DriveID, id
		data.Albums = maps.Clone(data.Albums)
		data.Albums[p.q.AlbumID] = AlbumPin{DriveID: t.DriveID, FolderID: id, DisplayName: t.DisplayName}
	}
	if resolved != t || !p.unchanged(t, data) || !s.live() {
		return ErrDedupUnavailable
	}
	return nil
}
