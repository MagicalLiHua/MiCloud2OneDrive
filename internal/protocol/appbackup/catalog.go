// Package appbackup implements the v1/v2 AppBackup catalog and task routes.
package appbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Response = state.Response
type obj = map[string]any

const StatePath = "appbackup/state.json"

func manifestPath(id string) string { return "appbackup/snapshots/" + id + ".json" }

var (
	digestRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	shaRE       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	mdRE        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	catalogMu   sync.Mutex
	errSnapshot = problem{409, "INVALID_SNAPSHOT"}
	errInvalid  = problem{400, "invalid request"}
	errMissing  = problem{404, "SNAPSHOT_NOT_FOUND"}
	errDeleted  = problem{404, "SNAPSHOT_DELETED"}
	errWork     = problem{409, "WORKING_ID_MISMATCH"}
	errNotReady = problem{409, "BACKUP_NOT_READY"}
	errCAS      = problem{409, "INDEX_CHANGED"}
)

type problem struct {
	code    int
	message string
}

func (e problem) Error() string { return e.message }
func ok(data obj) Response      { r := state.OK(data); r.Body["description"] = "ok"; return r }
func fail(e error) Response {
	p := problem{502, "STORAGE_UNAVAILABLE"}
	switch v := e.(type) {
	case problem:
		p = v
	case *ledger.BlobError:
		p = problem{v.Code, v.Reason}
	}
	r := state.Error(p.code, p.message)
	r.Body["data"] = obj{}
	return r
}

func key(s string) bool    { return state.ID(strings.ReplaceAll(s, "/", "-")) != "" }
func pkgKey(s string) bool { return key(s) && !config.IsExcludedPackage(strings.ToLower(s)) }
func text(v ...any) string { return state.Text(state.First(v...)) }
func validID(n int64) bool { return n > 0 && n <= ledger.MaxSafeInteger }
func selected(p obj) bool  { return state.Has(p, "backupId") || state.Has(p, "snapshotId") }
func hash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

type file struct {
	FileID string `json:"fileId"`
	ledger.BlobInfo
	FilePath string `json:"filePath,omitempty"`
	FileType any    `json:"fileType,omitempty"`
	Modified *int64 `json:"clientModifyTimeNs,omitempty"`
}

func (f *file) UnmarshalJSON(raw []byte) error {
	if !required(raw, "fileId", "size", "sha1", "md5") {
		return errSnapshot
	}
	type plain file
	return json.Unmarshal(raw, (*plain)(f))
}

type packageInfo struct {
	Name        string `json:"pkgName"`
	Label       string `json:"label"`
	Files       []file `json:"files"`
	APK         *file  `json:"apk,omitempty"`
	VersionName string `json:"versionName,omitempty"`
	VersionCode int64  `json:"versionCode,omitempty"`
	MD5         string `json:"pkgMd5,omitempty"`
	WorkingID   int64  `json:"workingId,omitempty"`
	Count       *int64 `json:"expectedFileCount,omitempty"`
}

func (p *packageInfo) files() []file {
	if p == nil {
		return nil
	}
	if p.APK == nil {
		return p.Files
	}
	return append([]file{*p.APK}, p.Files...)
}

func (p *packageInfo) dataSize() int64 {
	var n int64
	for _, f := range p.Files {
		n += f.Size
	}
	return n
}

type packages map[string]*packageInfo

func (p packages) all() []file {
	var a []file
	for _, v := range p {
		a = append(a, v.files()...)
	}
	return a
}

func (p packages) size() int64 {
	var n int64
	for _, f := range p.all() {
		n += f.Size
	}
	return n
}

func names[T any](m map[string]T) []string {
	a := make([]string, 0, len(m))
	for s := range m {
		a = append(a, s)
	}
	sort.Strings(a)
	return a
}

type summary struct {
	ID           int64  `json:"backupId"`
	Time         int64  `json:"backupTime"`
	Complete     bool   `json:"complete"`
	Snapshot     string `json:"snapshotId"`
	Size         int64  `json:"size"`
	Count        int    `json:"fileCount"`
	PackageCount int    `json:"packageCount"`
}

type ref struct {
	summary
	Removed []string `json:"removedPackages,omitempty"`
}

type deviceInfo struct {
	UDID       string `json:"udid"`
	Product    string `json:"product"`
	Icon       string `json:"productIconUrl"`
	Protocol   int    `json:"protocolVersion"`
	Encryption int    `json:"encryptVersion"`
}

type manifest struct {
	Version  int  `json:"version"`
	Complete bool `json:"complete"`
	deviceInfo
	ID       int64    `json:"backupId"`
	Time     int64    `json:"backupTime"`
	Packages packages `json:"packages"`
}

type device struct {
	deviceInfo
	DeviceID   string          `json:"deviceId"`
	Switch     int64           `json:"switchState"`
	BackupTime int64           `json:"backupTime"`
	ModifyTime int64           `json:"modifyTime"`
	Size       int64           `json:"size"`
	Next       int64           `json:"nextBackupId"`
	Active     int64           `json:"activeBackupId"`
	Staging    int64           `json:"stagingBackupId"`
	Version    int             `json:"snapshotVersion,omitempty"`
	Packages   packages        `json:"packages"`
	Backups    map[string]*ref `json:"backups"`
}

type pending struct {
	Name     string           `json:"pkgName"`
	Path     string           `json:"filePath"`
	Type     any              `json:"fileType"`
	Required bool             `json:"required"`
	Expected *ledger.BlobInfo `json:"expected,omitempty"`
}

type work struct {
	ID       int64              `json:"workingId"`
	Implicit bool               `json:"implicit,omitempty"`
	Product  string             `json:"product,omitempty"`
	DeviceID string             `json:"deviceId,omitempty"`
	Packages packages           `json:"packages"`
	Pending  map[string]pending `json:"pending"`
	Expected []obj              `json:"expected"`
	Count    *int64             `json:"expectedFileCount,omitempty"`
}

type document struct {
	Devices      map[string]*device      `json:"devices"`
	Tasks        map[string]obj          `json:"tasks"`
	Working      map[string]*work        `json:"working"`
	SwitchStates obj                     `json:"switchStates"`
	NextTask     int64                   `json:"nextTaskId,omitempty"`
	Last         []int64                 `json:"lastPkgTaskIds,omitempty"`
	Outbox       map[string]CleanupBatch `json:"cleanupOutbox,omitempty"`
}

type Store interface {
	ledger.JSONStore
	Quota(context.Context) (provider.QuotaInfo, *provider.Error)
}

// IndexCAS is required for multi-process writers. expected is the exact
// previous JSON (nil for creation); false means the index changed.
type IndexCAS interface {
	CompareAndSwapJSON(ctx context.Context, path string, expected json.RawMessage, next any) (bool, error)
}

// ManifestStore removes a manifest only. A missing object is success.
type ManifestStore interface {
	RemoveManifest(context.Context, string) error
}

// All writers for one catalog must share a single live BlobEngine. Pending
// recovery treats a missing in-memory ticket as abandoned; index CAS cannot
// distinguish a restart from a second engine with a different session map.
// Retire the old engine before opening a replacement.
type Handler struct {
	Store        Store
	Blobs        *ledger.BlobEngine
	MaxSnapshots int
	CleanupQueue Enqueuer
}

type AppBackupV2 = Handler

func NewAppBackupV2(s Store, b *ledger.BlobEngine) *Handler {
	return &Handler{Store: s, Blobs: b, MaxSnapshots: 3}
}

type tx struct {
	*Handler
	*document
	ctx     context.Context
	raw     json.RawMessage
	dirty   bool
	cancel  string
	pruned  *CleanupBatch
	batchID string
	files   map[string]ledger.BlobFile
}

func (h *Handler) load(ctx context.Context) (*tx, error) {
	var raw json.RawMessage
	found, e := h.Store.GetJSON(ctx, StatePath, &raw)
	if e != nil {
		return nil, e
	}
	d := &document{}
	if found {
		var fields obj
		if json.Unmarshal(raw, d) != nil ||
			json.Unmarshal(raw, &fields) != nil ||
			d.Devices == nil ||
			d.Tasks == nil ||
			state.Has(fields, "working") && d.Working == nil {
			return nil, errSnapshot
		}
		if state.Has(fields, "cleanupOutbox") && d.Outbox == nil {
			return nil, errOutbox
		}
		for k, b := range d.Outbox {
			if !digestRE.MatchString(k) || b.Pruned == nil || b.Candidates == nil || !b.valid() {
				return nil, errOutbox
			}
		}
		for id, dev := range d.Devices {
			if !key(id) || dev == nil || dev.UDID != id || dev.Backups == nil {
				return nil, errSnapshot
			}
		}
		for _, w := range d.Working {
			if w == nil || !validID(w.ID) || w.Packages == nil || w.Pending == nil || w.Expected == nil {
				return nil, errSnapshot
			}
		}
	} else {
		d.Devices = map[string]*device{}
		d.Tasks = map[string]obj{}
	}
	if d.Working == nil {
		d.Working = map[string]*work{}
	}
	if d.SwitchStates == nil {
		d.SwitchStates = obj{}
	}
	return &tx{Handler: h, document: d, ctx: ctx, raw: raw}, nil
}

func (t *tx) save() error {
	if s, ok := t.Store.(IndexCAS); ok {
		swapped, e := s.CompareAndSwapJSON(t.ctx, StatePath, t.raw, t.document)
		if e != nil {
			return e
		}
		if !swapped {
			return errCAS
		}
		return nil
	}
	// Provider-only mode is single-writer: catalogMu spans the entire
	// transaction. Re-check before replacing, never retry an ambiguous write.
	var current json.RawMessage
	found, e := t.Store.GetJSON(t.ctx, StatePath, &current)
	if e != nil {
		return e
	}
	if found != (t.raw != nil) || !bytes.Equal(current, t.raw) {
		return errCAS
	}
	if e = t.Store.PutJSONAtomic(t.ctx, StatePath, t.document); e != nil {
		return e
	}
	return nil
}

func (t *tx) ensure(id string) *device {
	if d := t.Devices[id]; d != nil {
		return d
	}
	d := &device{
		deviceInfo: deviceInfo{UDID: id,
			Product:  "houji",
			Protocol: 2},
		DeviceID: id,
		Switch:   1,
		Next:     1,
		Packages: packages{},
		Backups:  map[string]*ref{},
	}
	t.Devices[id] = d
	return d
}

func (m manifest) reference(raw []byte) (*ref, error) {
	if m.Version != 1 || !m.Complete || !validID(m.ID) || len(m.Packages) == 0 {
		return nil, errSnapshot
	}
	r := &ref{summary: summary{ID: m.ID, Time: m.Time, Complete: true, Snapshot: hash(raw), PackageCount: len(m.Packages)}}
	for name, p := range m.Packages {
		if p == nil || !pkgKey(name) || p.Name != name || len(p.files()) == 0 {
			return nil, errSnapshot
		}
		seen := map[string]bool{}
		for _, f := range p.Files {
			if f.FilePath == "" || seen[f.FilePath] {
				return nil, errSnapshot
			}
			seen[f.FilePath] = true
		}
		for _, f := range p.files() {
			if f.FileID == "" ||
				!shaRE.MatchString(f.SHA1) ||
				!mdRE.MatchString(f.MD5) ||
				f.Size < 0 ||
				f.Size > ledger.MaxSafeInteger-r.Size {
				return nil, errSnapshot
			}
			r.Size += f.Size
			r.Count++
		}
	}
	return r, nil
}

func (d *device) legacy() manifest {
	pkgs := packages{}
	for name, p := range d.Packages {
		if len(p.files()) > 0 {
			pkgs[name] = p
		}
	}
	return manifest{1, true, d.deviceInfo, max(1, d.Active), d.BackupTime, pkgs}
}

func (r *ref) matches(p obj) bool {
	return (!state.Has(p, "backupId") || text(p["backupId"]) == text(r.ID)) && (!state.Has(p, "snapshotId") || p["snapshotId"] == r.Snapshot)
}

func (d *device) catalog(p obj) ([]*ref, error) {
	var refs []*ref
	if d.Version == 0 {
		if d.Packages == nil {
			return nil, errSnapshot
		}
		for _, pkg := range d.Packages {
			if pkg == nil {
				return nil, errSnapshot
			}
		}
		for _, r := range d.Backups {
			if r != nil && r.Snapshot != "" {
				return nil, errSnapshot
			}
		}
		m := d.legacy()
		if len(m.Packages) == 0 {
			if d.Active != 0 && d.Size != 0 {
				return nil, errSnapshot
			}
			return nil, nil
		}
		raw, e := ledger.WireJSON(m)
		if e != nil {
			return nil, e
		}
		r, e := m.reference(raw)
		if e != nil {
			return nil, e
		}
		if old := d.Backups[text(d.Active)]; old != nil {
			partial := d.Size == r.Size && d.ModifyTime >= old.Time && old.PackageCount > r.PackageCount && old.Size >= r.Size
			if old.ID != r.ID || !partial && (old.Size != r.Size || old.PackageCount != r.PackageCount) {
				return nil, errSnapshot
			}
		}
		if r.matches(p) {
			refs = append(refs, r)
		}
		return refs, nil
	}
	if d.Version != 1 {
		return nil, errSnapshot
	}
	for k, r := range d.Backups {
		if r == nil || !validID(r.ID) || text(r.ID) != k {
			if selected(p) {
				continue
			}
			return nil, errSnapshot
		}
		if r.matches(p) {
			refs = append(refs, r)
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID > refs[j].ID })
	if !selected(p) && (len(refs) == 0 || refs[0].ID != d.Active) {
		return nil, errSnapshot
	}
	return refs, nil
}

func (t *tx) verify(files []file, physical bool) error {
	seen := map[string]ledger.BlobInfo{}
	for _, f := range files {
		if info, ok := seen[f.FileID]; ok {
			if f.BlobInfo != info {
				return errSnapshot
			}
			continue
		}
		if t.Blobs == nil {
			return problem{503, "BLOB_ENGINE_UNAVAILABLE"}
		}
		if t.files == nil {
			index, err := t.Blobs.FileIndex(t.ctx)
			if err != nil {
				return err
			}
			t.files = index
		}
		b, exists := t.files[f.FileID]
		if !exists || b.BlobInfo != f.BlobInfo {
			return problem{409, "SNAPSHOT_BLOB_MISMATCH"}
		}
		if physical && t.Blobs.Verify(t.ctx, b.BlobInfo) != nil {
			return problem{409, "SNAPSHOT_BLOB_MISSING"}
		}
		seen[f.FileID] = f.BlobInfo
	}
	return nil
}

type view struct {
	manifest
	ref *ref
}

func (t *tx) read(d *device, r *ref) (view, error) {
	if !digestRE.MatchString(r.Snapshot) {
		return view{}, errSnapshot
	}
	var raw json.RawMessage
	var m manifest
	if d.Version == 0 {
		m = d.legacy()
		raw, _ = ledger.WireJSON(m)
	} else {
		found, e := t.Store.GetJSON(t.ctx, manifestPath(r.Snapshot), &raw)
		if e != nil {
			return view{}, e
		}
		if !found {
			return view{}, errMissing
		}
		if json.Unmarshal(raw, &m) != nil {
			return view{}, errSnapshot
		}
	}
	b, e := ledger.CompactJS(raw)
	if e != nil || m.UDID != d.UDID {
		return view{}, errSnapshot
	}
	check, e := m.reference(b)
	if e != nil || check.summary != r.summary {
		return view{}, errSnapshot
	}
	for _, name := range r.Removed {
		if m.Packages[name] == nil {
			return view{}, errSnapshot
		}
		delete(m.Packages, name)
	}
	if e = t.verify(m.Packages.all(), false); e != nil {
		return view{}, e
	}
	return view{m, r}, nil
}

func (t *tx) view(id string, p obj) (view, error) {
	d := t.ensure(id)
	refs, e := d.catalog(p)
	if e != nil {
		return view{}, e
	}
	if len(refs) > 0 {
		v, e := t.read(d, refs[0])
		if e == nil && selected(p) && len(v.Packages) == 0 {
			return view{}, errDeleted
		}
		return v, e
	}
	if selected(p) {
		return view{}, errMissing
	}
	pkgs := d.Packages
	if w := t.Working[id]; w != nil && w.Implicit {
		pkgs = w.Packages
	}
	return view{manifest: manifest{deviceInfo: d.deviceInfo, ID: d.Active, Packages: pkgs}}, nil
}

func (t *tx) putManifest(m manifest, r *ref) error {
	raw, e := ledger.WireJSON(m)
	if e != nil || hash(raw) != r.Snapshot {
		return errSnapshot
	}
	path := manifestPath(r.Snapshot)
	var existing json.RawMessage
	found, err := t.Store.GetJSON(t.ctx, path, &existing)
	if err != nil {
		return err
	}
	if found {
		b, e := ledger.CompactJS(existing)
		if e != nil || !bytes.Equal(raw, b) {
			return errSnapshot
		}
		return nil
	}
	if e := t.Store.PutJSONAtomic(t.ctx, path, json.RawMessage(raw)); e != nil {
		return e
	}
	return nil
}

func (t *tx) indexLegacy(d *device, refs []*ref) error {
	if d.Version != 0 {
		return nil
	}
	if len(refs) > 0 {
		if e := t.putManifest(d.legacy(), refs[0]); e != nil {
			return e
		}
	}
	d.Version = 1
	d.Backups = map[string]*ref{}
	d.Packages = packages{}
	for _, r := range refs {
		d.Backups[text(r.ID)] = r
	}
	return nil
}

func (t *tx) task(name string, size, now int64) int64 {
	if t.NextTask == 0 {
		t.NextTask = 1001
	}
	id := t.NextTask
	t.NextTask++
	task := obj{"taskId": id, "status": "SUCCESS", "backupSize": size, "ts": now, "errCode": 0}
	if name != "" {
		task["pkgName"] = name
	}
	t.Tasks[text(id)] = task
	t.dirty = true
	return id
}

func (t *tx) publish(d *device, w *work) (obj, error) {
	if w == nil || len(w.Packages) == 0 {
		return nil, errNotReady
	}
	for _, p := range w.Pending {
		if p.Required {
			return nil, errNotReady
		}
	}
	for name := range w.Packages {
		if !w.ready(name) {
			return nil, errNotReady
		}
	}
	for _, p := range w.Expected {
		if w.Packages[text(p["pkgName"])] == nil {
			return nil, errNotReady
		}
	}
	refs, e := d.catalog(nil)
	if e != nil {
		return nil, e
	}
	if len(refs) > 0 && refs[0].ID >= w.ID {
		return nil, errSnapshot
	}
	now := time.Now().UnixMilli()
	m := manifest{1, true, d.deviceInfo, w.ID, now, w.Packages}
	m.Product = text(w.Product, d.Product)
	raw, e := ledger.WireJSON(m)
	if e != nil {
		return nil, e
	}
	r, e := m.reference(raw)
	if e != nil {
		return nil, e
	}
	if w.Count != nil && *w.Count != int64(r.Count) {
		return nil, problem{409, "FILE_COUNT_MISMATCH"}
	}
	if e = t.verify(m.Packages.all(), true); e != nil {
		return nil, e
	}
	limit := t.MaxSnapshots
	if limit == 0 {
		limit = 3
	}
	if limit < 1 {
		return nil, errSnapshot
	}
	pruned := refs[min(limit-1, len(refs)):]
	batch := CleanupBatch{[]string{}, []string{}}
	candidates := map[string]bool{}
	for _, old := range pruned {
		v, e := t.read(d, old)
		if e != nil {
			return nil, e
		}
		batch.Pruned = append(batch.Pruned, old.Snapshot)
		for _, f := range v.Packages.all() {
			candidates[f.SHA1] = true
		}
	}
	batch.Candidates = names(candidates)
	if e = t.indexLegacy(d, refs); e != nil {
		return nil, e
	}
	if e = t.putManifest(m, r); e != nil {
		return nil, e
	}
	d.Backups[text(w.ID)] = r
	for _, old := range pruned {
		delete(d.Backups, text(old.ID))
	}
	d.Product = m.Product
	d.DeviceID = text(w.DeviceID, d.DeviceID)
	d.Active = w.ID
	d.Next = w.ID + 1
	d.Staging = 0
	d.BackupTime = now
	d.ModifyTime = now
	d.Size = r.Size
	delete(t.Working, d.UDID)
	task := t.task("", r.Size, now)
	if len(pruned) > 0 {
		if t.Outbox == nil {
			t.Outbox = map[string]CleanupBatch{}
		}
		t.Outbox[r.Snapshot] = batch
		t.pruned = &batch
		t.batchID = r.Snapshot
	}
	return obj{
		"taskId":            task,
		"expireTime":        now + 3600000,
		"interval":          100,
		"backupId":          w.ID,
		"snapshotId":        r.Snapshot,
		"prunedSnapshotIds": batch.Pruned,
		"cleanupPending":    []string{},
	}, nil
}
