package httpapi

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/appbackup"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/notes"
	"github.com/huali/m2od/internal/protocol/pdc"
	"github.com/huali/m2od/internal/protocol/sfs"
	"github.com/huali/m2od/internal/protocol/status"
	"github.com/huali/m2od/internal/provider"
)

type protocolBlobs interface {
	sfs.BlobStore
	notes.BlobStore
}

// The dashboard is read-only: observe quota calls rather than initiating a
// Graph request (and possibly refreshing credentials) from its Source.
type quotaSampler struct {
	provider.StorageProvider
	last atomic.Pointer[provider.QuotaInfo]
}

func (s *quotaSampler) Quota(ctx context.Context) (provider.QuotaInfo, *provider.Error) {
	q, err := s.StorageProvider.Quota(ctx)
	if err == nil {
		s.last.Store(&q)
	}
	return q, err
}

type protocols struct {
	store         *quotaSampler
	gallery       *gallery.Service
	dir           string
	reader        gallery.AlbumReader
	chunkBytes    *atomic.Int64
	uploads       uploadProfiles
	galleryLoaded atomic.Bool
	dashboard     status.DashboardHandler
	backup        *appbackup.Handler
	pdc           *pdc.Engine
	sfs           sfs.Handler
	notes         notes.Handler
	media         *notes.NoteMedia
	sync          micloudsync.Handler
}

func newProtocols(store provider.StorageProvider, blobs *ledger.BlobEngine, media protocolBlobs, parts micloudsync.PartReader, g *gallery.Service, summary func() map[string]any, cacheInfo func() state.M, dir string) *protocols {
	started := time.Now()
	samples := &quotaSampler{StorageProvider: store}
	attachments := &notes.NoteMedia{Store: store, Blobs: media, Window: mediaWindow(dir)}
	backup := appbackup.NewAppBackupV2(store, blobs)
	backup.CleanupQueue = appbackup.NewBackupCleanupQueue(store, backup.RemoveUnretainedManifest)
	p := &protocols{
		store:   samples,
		gallery: g,
		dir:     dir,
		backup:  backup,
		pdc:     pdc.NewEngine(store, blobs),
		sfs:     sfs.Handler{Store: samples, Blobs: media},
		notes:   notes.Handler{Store: store, Media: attachments},
		media:   attachments,
		// Native SMS/call-log sync must not fall back to legacy unscoped requests.
		sync: micloudsync.Handler{Store: store, Parts: parts},
	}
	p.dashboard.Source = func(context.Context) (state.M, error) {
		// Both services run in this process. A dangling symlink or a marker
		// that cannot be inspected also disables steady writes.
		service := state.M{"ok": true, "version": Version, "uptimeMs": time.Since(started).Milliseconds()}
		_, err := os.Lstat(filepath.Join(dir, "gallery-steady.disabled"))
		var quota state.M
		if q := samples.last.Load(); q != nil {
			quota = state.M{"quotaKnown": status.QuotaKnown(*q), "total": q.Total, "used": q.Used, "remaining": q.Remaining}
		}
		auth := summary()
		ttl := auth["ttlMs"]
		if auth["configured"] == false {
			ttl = nil
		}
		var cacheView state.M
		if cacheInfo != nil {
			cs := cacheInfo()
			cacheView = state.M{"bytes": cs["bytes"], "maxBytes": cs["maxBytes"], "hitRatio": cs["hitRatio"]}
		}
		return state.M{
			"services": state.M{"micloudd": service, "cloudpierd": service},
			"sync":     state.M{"mode": p.rollout()["mode"], "killSwitch": !os.IsNotExist(err)},
			"gallery":  g.DashboardSnapshot(),
			"quota":    quota,
			"cache":    cacheView,
			"auth":     state.M{"configured": auth["configured"], "ttlMs": ttl},
		}, nil
	}
	return p
}

// Native status uses the same live, revocable grants as the media routes.
// The Go core has no separate native text pilot guard.
func (p *protocols) nativeStatus(ctx context.Context, sessions int) state.M {
	active := func(kind string) bool {
		reply, ok := p.media.Handle(ctx, "GET", "/local/note-media/policy", state.M{"type": kind}, "")
		return ok && reply.StatusCode == 200 && state.Map(reply.Body["data"])["active"] == true
	}
	return state.M{"galleryActive": p.rollout()["mode"] == "steady", "textGuard": false,
		"imageActive": active("note_img"), "audioActive": active("note_rec"), "sessions": sessions}
}

// The owner can grant a short-lived, item-specific media window at startup.
// A malformed grant is closed, and removing or replacing it revokes the grant.
func mediaWindow(dir string) *notes.MediaWindow {
	path := filepath.Join(dir, "note-media-window.json")
	const limit = 4096
	raw, err := config.ReadPrivateFile(path, limit)
	closed := &notes.MediaWindow{}
	if err != nil {
		return closed
	}
	v, err := gallery.ParseUniqueJSON(raw)
	doc := state.Map(v)
	if err != nil || len(doc) != 2 || !state.Count(doc["expiresAt"]) {
		return closed
	}
	var items []notes.MediaItem
	for _, row := range state.Array(doc["items"]) {
		item := state.Map(row)
		if len(item) != 3 || !state.Count(item["size"]) {
			return closed
		}
		kind, _ := item["type"].(string)
		sha, _ := item["sha1"].(string)
		items = append(items, notes.MediaItem{Type: kind, SHA1: sha, Size: state.Int(item["size"])})
	}
	return notes.NewMediaWindow(items, state.Int(doc["expiresAt"]), func() bool {
		now, e := config.ReadPrivateFile(path, limit)
		return e == nil && bytes.Equal(raw, now)
	})
}

// Once primed, read Gallery's atomic snapshot without waiting for the
// writer mutex held during a long media publication.
func (p *protocols) loadGallery(ctx context.Context) bool {
	if p.galleryLoaded.Load() {
		return true
	}
	if p.gallery.Load(ctx) != nil {
		return false
	}
	p.galleryLoaded.Store(true)
	return true
}

// A failed cold-start sample must not require opening the native quota page.
func (p *protocols) primeWithRetry(parent context.Context, delay time.Duration) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	p.prime(ctx)
	cancel()
	for p.store.last.Load() == nil {
		select {
		case <-parent.Done():
			return
		case <-time.After(delay):
		}
		if p.store.last.Load() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		_, _ = p.store.Quota(ctx)
		cancel()
		delay = min(delay*2, 5*time.Minute)
	}
}
func (p *protocols) prime(ctx context.Context) {
	_, _ = p.store.Quota(ctx)
	p.loadGallery(ctx)
}

func (p *protocols) handle(ctx context.Context, method, path string, query url.Values, params state.M, origin string) (state.Response, bool) {
	if path == "/mic/gallery/v3/flush" {
		if method != "POST" {
			return state.Error(405, "METHOD_NOT_ALLOWED"), true
		}
		// Writes are synchronous. Cross the writer lock, expiring stale
		// tickets only; live KSS reservations are not queued writes.
		p.gallery.ExpireUploads()
		return state.Response{StatusCode: 200, Body: state.M{"pending": 0}}, true
	}
	// AppBackup selects actions by path alone. Even file/exists may
	// attach data to a draft, so allow only known read actions via GET.
	if method != "POST" && strings.HasPrefix(path, "/mic/appbackup/") {
		_, action, _ := strings.Cut(path, "/user/")
		if method != "GET" {
			return state.Error(405, "METHOD_NOT_ALLOWED"), true
		}
		switch action {
		case "cloud/control/list", "device_info", "quota", "all_backups", "total/task/query", "pkg/task/query",
			"request_download", "summary", "restore", "app/summary", "apk/data/file/list":
		default:
			return state.Error(405, "METHOD_NOT_ALLOWED"), true
		}
	}
	// Keep handlers with reservations, cursor keys and upload state alive
	// across requests. Only the quota callbacks need request-local context.
	quota := status.QuotaHandler{
		Store:        p.store,
		Breakdown:    func() *status.Breakdown { return p.breakdown(ctx) },
		RecordCounts: func() *status.RecordCounts { return p.counts(ctx, params["types"]) },
	}
	for _, handle := range []func(context.Context, string, string, state.M, string) (state.Response, bool){
		p.dashboard.Handle, quota.Handle, p.backup.Handle, p.handleGallery,
		p.sfs.Handle, p.media.Handle, p.notes.Handle, p.sync.Handle,
	} {
		if reply, ok := handle(ctx, method, path, params, origin); ok {
			return reply, true
		}
	}
	return p.pdc.Handle(ctx, method, path, query, params, origin)
}

// A confirmed absent document represents an empty collection. On provider
// failure or corrupt data omit that counter rather than overriding a native
// count with zero. Never forward rows or free-form values to the status API.
func (p *protocols) collection(ctx context.Context, path, key string) state.M {
	var doc state.M
	found, e := p.store.GetJSON(ctx, path, &doc)
	if e != nil {
		return nil
	}
	if !found {
		return state.M{}
	}
	return state.Map(doc[key])
}

func (p *protocols) recorder(ctx context.Context) (*int64, int64) {
	rows := p.collection(ctx, "sfs/recorder/state.json", "files")
	if rows == nil {
		return nil, 0
	}
	var count, size int64
	for _, v := range rows {
		r := state.Map(v)
		if r != nil && r["status"] != "deleted" && r["status"] != "purged" {
			count++
			size += max(0, state.Int(r["size"]))
		}
	}
	return &count, size
}

func (p *protocols) breakdown(ctx context.Context) *status.Breakdown {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	p.loadGallery(ctx)
	_, recorded := p.recorder(ctx)
	var backups int64
	for _, v := range p.collection(ctx, appbackup.StatePath, "devices") {
		backups += max(0, state.Int(state.Map(v)["size"]))
	}
	return &status.Breakdown{GalleryBytes: p.gallery.Breakdown().GalleryBytes, RecorderBytes: recorded, BackupBytes: backups}
}

func (p *protocols) counts(ctx context.Context, types any) *status.RecordCounts {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	filter := state.Array(state.Decode(types))
	want := func(kind string) bool { return filter == nil || slices.Contains(filter, any(kind)) }
	out := &status.RecordCounts{}
	if want("gallery") && p.loadGallery(ctx) {
		g := p.gallery.Breakdown()
		out.Gallery = &status.GalleryCounts{MediaCount: g.MediaCount, VideoCount: g.VideoCount}
	}
	if want("recorder") {
		out.Recorder, _ = p.recorder(ctx)
	}
	if want("note") {
		if rows := p.collection(ctx, "notes/state.json", "entries"); rows != nil {
			var count int64
			for _, v := range rows {
				r := state.Map(v)
				if r != nil && r["type"] != "folder" && r["status"] != "deleted" && r["status"] != "purged" {
					count++
				}
			}
			out.Note = &count
		}
	}
	return out
}
