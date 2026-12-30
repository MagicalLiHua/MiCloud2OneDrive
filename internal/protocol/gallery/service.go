// Package gallery implements the owner Gallery v3 control plane. Only a
// host-supplied album reader and live provider proofs authorize publication.
package gallery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

type Query struct {
	AlbumID, AlbumLocalFile, FileName, SHA1 string
	Size                                    int64
}
type Target struct{ DriveID, FolderID, DisplayName, AlbumLocalFile, TargetPath string }

// LegacyTimestamp preserves a legacy verifiedAt value (positive integer ms or
// ISO-8601 UTC string) byte-for-byte while keeping AlbumPin comparable.
type LegacyTimestamp struct {
	raw string
}

func (t LegacyTimestamp) IsZero() bool { return t.raw == "" }

func (t LegacyTimestamp) MarshalJSON() ([]byte, error) {
	if t.raw == "" {
		return []byte("null"), nil
	}
	return []byte(t.raw), nil
}

func (t *LegacyTimestamp) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) == 0 {
		return errAlbumMap
	}
	if s[0] == '"' {
		var text string
		if json.Unmarshal(b, &text) != nil || !legacyISOTime.MatchString(text) {
			return errAlbumMap
		}
		t.raw = s
		return nil
	}
	if !legacyPosInt.MatchString(s) {
		return errAlbumMap
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return errAlbumMap
	}
	t.raw = s
	return nil
}

// OptionalCount preserves legacy verifiedCount including explicit zero while
// keeping AlbumPin comparable and omitting the key when absent.
type OptionalCount struct {
	val int64
	set bool
}

func (c OptionalCount) IsZero() bool { return !c.set }

func (c OptionalCount) MarshalJSON() ([]byte, error) {
	return strconv.AppendInt(nil, c.val, 10), nil
}

func (c *OptionalCount) UnmarshalJSON(b []byte) error {
	s := string(b)
	if !legacyNonNegInt.MatchString(s) {
		return errAlbumMap
	}
	var n int64
	if json.Unmarshal(b, &n) != nil || n < 0 {
		return errAlbumMap
	}
	c.val, c.set = n, true
	return nil
}

type AlbumPin struct {
	DriveID       string          `json:"driveId"`
	FolderID      string          `json:"folderId"`
	DisplayName   string          `json:"displayName"`
	VerifiedAt    LegacyTimestamp `json:"verifiedAt,omitzero"`
	VerifiedCount OptionalCount   `json:"verifiedCount,omitzero"`
	ListingSeal   string          `json:"listingSeal,omitempty"`
}
type PublishedPin struct {
	AlbumID string `json:"albumId"`
	ID      string `json:"id"`
	ETag    string `json:"eTag"`
	CTag    string `json:"cTag"`
}
type AlbumData struct {
	Version   int                     `json:"version"`
	Albums    map[string]AlbumPin     `json:"albums"`
	Published map[string]PublishedPin `json:"published"`
}

type State struct {
	TagCounter int64          `json:"tagCounter"`
	IDCounter  int64          `json:"idCounter"`
	Albums     map[string]Row `json:"albums"`
	Items      map[string]Row `json:"items"`
	Thumbnails map[string]Row `json:"thumbnails"`
	Setting    Row            `json:"setting"`
}

// StateStore owns one document. Read returns fs.ErrNotExist only for confirmed
// absence. Write must call guard immediately before publishing, and must not
// mutate the snapshot. A nil delta requires a full write (e.g. settings).
type StateStore interface {
	Read(context.Context) (Row, error)
	Write(ctx context.Context, snapshot Row, delta []Row, guard func() error) error
}

// JSONStateStore is the plain document implementation. It never interprets
// an unknown compressed/delta head as an empty gallery.
type JSONStateStore struct{ Provider provider.StorageProvider }

const statePath = "gallery/state.json"

func (s JSONStateStore) Read(ctx context.Context) (Row, error) {
	var raw json.RawMessage
	found, e := s.Provider.GetJSON(ctx, statePath, &raw)
	if e != nil {
		return nil, e
	}
	if !found {
		return nil, fs.ErrNotExist
	}
	v, err := ParseUniqueJSON(raw)
	if err != nil {
		return nil, err
	}
	r, ok := v.(Row)
	if !ok || has(r, "format") || has(r, "gzPath") {
		return nil, errState
	}
	return r, nil
}
func (s JSONStateStore) Write(ctx context.Context, snapshot Row, _ []Row, guard func() error) error {
	return s.WriteWithAttempt(ctx, snapshot, nil, guard, nil)
}

func (s JSONStateStore) WriteWithAttempt(ctx context.Context, snapshot Row, _ []Row, guard func() error, attempt func()) error {
	if err := guard(); err != nil {
		return err
	}
	if attempt != nil {
		attempt()
	}
	if e := s.Provider.PutJSONAtomic(ctx, statePath, snapshot); e != nil {
		return e
	}
	return nil
}

type Options struct {
	Config      config.Config
	Provider    provider.StorageProvider
	Store       StateStore
	AlbumReader AlbumReader
	// RequireAlbumMap disallows implicit map creation by a deployed host.
	RequireAlbumMap bool
	StartPaused     bool
	Blobs           BlobReader
	// StoreThumbnail commits a verified preview to the shared KSS blob store.
	StoreThumbnail func(ctx context.Context, itemID, resolution string, data []byte, sha1, md5 string) (string, error)
	Stages         StageFactory
	Journals       JournalFactory
	Intents        IntentStore
	Now            func() time.Time
	// Stock steady grants exclude album edits, settings and cross-album /
	// hidden transitions. Enable these owner-only metadata operations explicitly
	// in addition to Gallery.AllowChanges. Never changes a provider file.
	OwnerEdits bool
}

// Service has a single writer. Its immutable snapshot permits status sampling
// even while verification or a provider write is in progress.
type Service struct {
	mu         sync.Mutex
	closed     atomic.Bool
	bootHold   atomic.Bool
	opt        Options
	policy     *SteadyPolicy
	albums     *AlbumMap
	lookup     *TargetedLookup
	state      *State
	claims     *Claims
	claimsErr  error
	dedupIndex map[lookupContent][]string
	statCache  map[string]dedupStatEntry
	reserved   int64
	pending    map[string]*pendingUpload
	snapshot   atomic.Pointer[view]
	stampMu    sync.Mutex
	stampCache map[string]bool
	stampJobs  map[string]*stampJob
}
type dedupStatEntry struct {
	item      provider.Item
	expiresAt time.Time
}
type stampJob struct {
	done chan struct{}
	item provider.Item
	err  error
}
type view struct {
	count     int
	claimsErr error
	blocked   map[string]bool
	state     *State
	pending   map[string]int64
}

var errState = errors.New("gallery: unavailable or invalid state")
var errPaused = errors.New("GALLERY_MEDIA_PAUSED")

func NewService(opt Options) (*Service, error) {
	opt.Config.ApplyDefaults()
	if opt.Now == nil {
		opt.Now = time.Now
	}
	c := opt.Config
	if opt.Store == nil {
		if opt.Provider == nil {
			return nil, errState
		}
		opt.Store = JSONStateStore{opt.Provider}
	}
	if c.NetDial.ChunkBytes <= 0 || c.NetDial.ChunkBytes > config.MaxChunkBytes || c.NetDial.ChunkBytes%config.ChunkAlignment != 0 {
		return nil, errState
	}
	gate, e := NewSteadyPolicy(c.Gallery, c.DataDir, opt.Now)
	if e != nil {
		return nil, e
	}
	if opt.Intents == nil {
		opt.Intents = FileStore{Dir: c.DataDir}
	}
	s := &Service{opt: opt, policy: gate, pending: map[string]*pendingUpload{}, reserved: 100000}
	s.albums = NewAlbumMap(c.DataDir, c.Gallery.AppFolderRoot, opt.AlbumReader)
	s.albums.required = opt.RequireAlbumMap
	s.bootHold.Store(opt.StartPaused)
	s.lookup = NewTargetedLookup(opt.Provider, c.DataDir, c.Gallery.AppFolderRoot, c.Gallery.MaxFileBytes, opt.Now)
	return s, nil
}

func (s *Service) active() error {
	if s.closed.Load() || s.bootHold.Load() {
		return errPaused
	}
	return s.policy.Active()
}

func (s *Service) publishView() {
	var blocked map[string]bool
	if s.claims != nil && len(s.claims.blocked) > 0 {
		blocked = s.claims.blocked
	}
	v := &view{state: s.state, count: len(s.pending), claimsErr: s.claimsErr, blocked: blocked, pending: map[string]int64{}}
	for _, u := range s.pending {
		if u.res == "" && (s.state == nil || s.state.Items[u.id] == nil) {
			v.pending[u.id] = u.created.UnixMilli()
		}
	}
	s.snapshot.Store(v)
}

// Load primes Breakdown and DashboardSnapshot without starting a sync.
func (s *Service) Load(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(ctx)
}
func (s *Service) load(ctx context.Context) error {
	if s.closed.Load() {
		return errPaused
	}
	if s.state != nil {
		return nil
	}
	raw, err := s.opt.Store.Read(ctx)
	st := &State{IDCounter: 100000, Items: map[string]Row{}, Albums: map[string]Row{}, Thumbnails: map[string]Row{}, Setting: Row{}}
	if err == nil {
		if raw == nil || has(raw, "format") || has(raw, "gzPath") {
			return errState
		}
		for _, k := range []string{"items", "albums", "thumbnails"} {
			if raw[k] == nil {
				return errState
			}
		}
		b, e := json.Marshal(raw)
		if e != nil {
			return errState
		}
		// Decode only the known keys, avoiding case-insensitive struct aliases.
		if len(raw) > 6 {
			return errState
		}
		for k := range raw {
			switch k {
			case "tagCounter", "idCounter", "items", "albums", "thumbnails", "setting":
			default:
				return errState
			}
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if e = dec.Decode(st); e != nil || st.Setting == nil || st.TagCounter < 0 || st.IDCounter < 0 {
			return errState
		}
		for _, rows := range []map[string]Row{st.Albums, st.Items} {
			for id, r := range rows {
				if r == nil || !validID(id) || text(r["id"]) != id {
					return errState
				}
				if n := number(r["tag"]); n > st.TagCounter {
					st.TagCounter = n
				}
				if n := number(id); n <= maxSafeInteger && n > st.IDCounter {
					st.IDCounter = n
				}
			}
		}
		if st.TagCounter > maxSafeInteger || st.IDCounter > maxSafeInteger {
			return errState
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.reserved = max(s.reserved, st.IDCounter)
	s.state = st
	s.resetClaims()
	s.publishView()
	return nil
}

func (s *Service) nextID() string {
	for s.reserved < maxSafeInteger {
		s.reserved++
		id := strconv.FormatInt(s.reserved, 10)
		if s.state.Items[id] == nil && s.state.Albums[id] == nil {
			return id
		}
	}
	return ""
}

func (s *Service) resetClaims() {
	s.claims, s.claimsErr, s.dedupIndex = nil, nil, nil
	if s.state != nil {
		s.claims, s.claimsErr = BuildScopedClaims(s.state, nil)
		s.dedupIndex = buildDedupIndex(s.state)
	}
}
func (s *Service) index() *Claims { return s.claims }

func rowsAsObject(rows map[string]Row) Row {
	m := make(Row, len(rows))
	for id, r := range rows {
		m[id] = r
	}
	return m
}

// Transactions copy only the collections and rows they change. All older
// snapshots remain readable, including after a failed publication.
type transaction struct {
	State
	delta                     []Row
	clonedAlbums, clonedItems bool
	writeAttempted            bool
}

func (s *Service) begin() *transaction {
	return &transaction{State: *s.state}
}
func (t *transaction) upsert(r Row, album bool) {
	id := text(r["id"])
	if number(id) <= maxSafeInteger {
		t.IDCounter = max(t.IDCounter, number(id))
	}
	t.TagCounter++
	r["tag"] = t.TagCounter
	kind := "upsertItem"
	if album {
		if !t.clonedAlbums {
			t.Albums = maps.Clone(t.Albums)
			t.clonedAlbums = true
		}
		kind = "upsertAlbum"
		t.Albums[id] = r
	} else {
		if !t.clonedItems {
			t.Items = maps.Clone(t.Items)
			t.clonedItems = true
		}
		t.Items[id] = r
	}
	t.delta = append(t.delta, Row{"op": kind, "id": id, "value": r})
}
func (t *transaction) thumbs(id string, r Row) {
	t.Thumbnails = maps.Clone(t.Thumbnails)
	t.Thumbnails[id] = r
	t.delta = append(t.delta, Row{"op": "upsertItem", "id": id, "value": t.Items[id], "thumbnails": r})
}
func (s *Service) save(ctx context.Context, t *transaction, check func() error) error {
	if t.TagCounter > maxSafeInteger {
		return errState
	}
	guard := func() error {
		if ctx.Err() != nil || s.active() != nil {
			return errPaused
		}
		if check != nil {
			return check()
		}
		return nil
	}
	if e := guard(); e != nil {
		return e
	}
	if t.delta != nil {
		t.delta = append(t.delta, Row{"op": "setCounters", "tagCounter": t.TagCounter, "idCounter": t.IDCounter})
	}
	attempt := func() { t.writeAttempted = true }
	var err error
	handled := false
	if t.delta != nil {
		if fast, ok := s.opt.Store.(interface {
			WriteDelta(context.Context, int64, int64, []Row, func() error, func()) (bool, error)
		}); ok {
			handled, err = fast.WriteDelta(ctx, t.TagCounter, t.IDCounter, t.delta, guard, attempt)
		}
	}
	if !handled {
		raw := Row{"tagCounter": t.TagCounter, "idCounter": t.IDCounter, "items": rowsAsObject(t.Items), "albums": rowsAsObject(t.Albums), "thumbnails": rowsAsObject(t.Thumbnails), "setting": t.Setting}
		if store, ok := s.opt.Store.(interface {
			WriteWithAttempt(context.Context, Row, []Row, func() error, func()) error
		}); ok {
			err = store.WriteWithAttempt(ctx, raw, t.delta, guard, attempt)
		} else {
			// Legacy stores cannot distinguish a rejection from a lost reply.
			attempt()
			err = s.opt.Store.Write(ctx, raw, t.delta, guard)
		}
	}
	if err != nil {
		// An ambiguous write may have advanced the durable head. Reload it before
		// accepting further work; old leases cannot survive this revision boundary.
		s.state = nil
		s.statCache = nil
		s.resetClaims()
		s.publishView()
		return err
	}
	s.state = &t.State
	s.resetClaims()
	s.publishView()
	return guard()
}

// Breakdown follows Xiaomi status/records/detail: MediaCount counts
// non-video rows. GalleryBytes includes both media and videos.
type Breakdown struct {
	GalleryBytes int64 `json:"galleryBytes"`
	MediaCount   int64 `json:"mediaCount"`
	VideoCount   int64 `json:"videoCount"`
	AlbumCount   int64 `json:"albumCount"`
}

func (s *Service) Breakdown() Breakdown {
	var b Breakdown
	v := s.snapshot.Load()
	if v == nil || v.state == nil {
		return b
	}
	for _, a := range v.state.Albums {
		if active(a) {
			b.AlbumCount++
		}
	}
	for _, r := range v.state.Items {
		if active(r) {
			b.GalleryBytes += max(0, number(r["size"]))
			if r["type"] == "video" {
				b.VideoCount++
			} else {
				b.MediaCount++
			}
		}
	}
	return b
}

// DashboardSnapshot is the "gallery" member expected by the status handler.
// It never refreshes credentials, lists files, or exposes provider references.
func (s *Service) DashboardSnapshot() Row {
	v := s.snapshot.Load()
	if v == nil || v.state == nil {
		return nil
	}
	items, albums := Row{}, Row{}
	for id, r := range v.state.Items {
		item := Row{"status": text(r["status"])}
		for _, k := range []string{"pendingSince", "updatedAt", "createdAt"} {
			if n := number(r[k]); n >= 0 {
				item[k] = n
			}
		}
		items[id] = item
	}
	for id, r := range v.state.Albums {
		albums[id] = Row{"status": text(r["status"])}
	}
	for id, since := range v.pending {
		items[id] = Row{"status": "pending", "pendingSince": since}
	}
	return Row{"items": items, "albums": albums}
}

// RolloutView never exposes the native album inventory, map or provider
// pins. A denied view does not cancel previously admitted uploads.
func (s *Service) RolloutView() Row {
	_, v := s.inspect(false)
	return v
}

// ContentRef is for the trusted content/thumbnail router only. These fields
// must never be encoded as part of a Gallery response.
type ContentRef struct {
	ItemID string `json:"-"`
	MIME   string `json:"-"`
	Size   int64  `json:"-"`
	SHA1   string `json:"-"`
	Reuse  Row    `json:"-"`
}

// ResolveProviderItem translates a stock ID without allowing an HTTP caller
// to select a backend ID. A stored reuse recipe requires RestoreJPEG before
// serving the original, never a fallback to the unmodified remote bytes.
func (s *Service) ResolveProviderItem(ctx context.Context, id string) (ContentRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(ctx); err != nil {
		return ContentRef{}, err
	}
	return providerRef(s.visibleItem(id))
}

func providerRef(r Row) (ContentRef, error) {
	itemID, _ := r["_cloudpierItemId"].(string)
	if !validProviderID(itemID) {
		return ContentRef{}, fs.ErrNotExist
	}
	ref := ContentRef{ItemID: itemID, MIME: fallback(r["mimeType"], "application/octet-stream"), Size: number(r["size"]), SHA1: text(r["sha1"])}
	if has(r, "_cloudpierReuse") {
		recipe, _ := r["_cloudpierReuse"].(Row)
		if _, err := reuseCompile(recipe, ref.SHA1); err != nil || ref.Size < 1 || ref.Size > MaxReuseBytes {
			return ContentRef{}, errReuse
		}
		ref.Reuse = wireValue(recipe).(Row)
	}
	return ref, nil
}

func (s *Service) Shutdown() error {
	s.closed.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for token := range s.pending {
		err = errors.Join(err, s.discard(token))
	}
	return err
}
