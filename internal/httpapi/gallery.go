package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/provider"
	"github.com/huali/m2od/internal/provider/onedrive"
)

func newGallery(cfg config.Config, p provider.StorageProvider, store ledger.GalleryStore, blobs *ledger.BlobEngine, reader gallery.AlbumReader) (*gallery.Service, error) {
	// A map of cloud pins alone cannot prove that native sync is enabled.
	// Do not synthesize a native inventory from HTTP fields or cloud state.
	cfg.ApplyDefaults()
	paused := cfg.Gallery.Mode == "steady" && (p == nil || !galleryReady(cfg.DataDir, reader))
	// Even the 10 MiB network profile must not turn a 9 MiB video into
	// one in-memory chunk. Keep the streaming window aligned.
	if p != nil && cfg.Gallery.Mode == "steady" {
		p = galleryProvider{StorageProvider: p, dir: cfg.DataDir, reader: reader, defaultChunk: cfg.NetDial.ChunkBytes}
		cfg.NetDial.ChunkBytes = galleryWindow
	}
	disk := galleryDisk(cfg.DataDir)
	opt := gallery.Options{
		Config:          cfg,
		RequireAlbumMap: true,
		StartPaused:     paused,
		OwnerEdits:      cfg.Gallery.OwnerEdits,

		Provider:    p,
		Store:       ledger.NewGalleryDeltaLedger(store),
		AlbumReader: reader,
		Stages:      disk,
		Journals:    disk,
		Intents:     ledger.NewSteadyIntent(cfg.DataDir),
	}
	if blobs != nil {
		opt.Blobs = galleryBlobs{blobs, store}
		opt.StoreThumbnail = func(ctx context.Context, id, resolution string, data []byte, sha, md string) (string, error) {
			scope := "gallery/thumbnail/" + id + "/" + resolution
			session, err := blobs.CreateUploadSession(ctx, ledger.UploadRequest{
				BlobInfo: ledger.BlobInfo{Size: int64(len(data)), SHA1: sha, MD5: md},
				Binding:  ledger.Binding{Scope: scope},
			})
			if err != nil || session.Deduplicated {
				return session.FileID, err
			}
			receipt, err := blobs.AcceptUploadStream(ctx, session.UploadID, bytes.NewReader(data))
			if err != nil {
				blobs.CancelUpload(session.UploadID)
				return "", err
			}
			file, err := blobs.CommitUpload(ctx, session.UploadID, receipt.CommitMeta, scope)
			return file.FileID, err
		}
	}
	return gallery.NewService(opt)
}

// Local readiness check. Gallery re-reads and validates the full pin map,
// native album binding and independent root before authorizing each write.
func galleryPinsReady(dir string) bool {
	if _, err := gallery.ReadSteadyRoot(dir); err != nil {
		return false
	}
	return gallery.ValidateAlbumMap(dir) == nil
}

// verifyLedger replays the durable head and its referenced bytes in place.
// In particular, do not turn a missing or orphaned head into a new ledger.
type staticGalleryStore struct{ raw gallery.Row }

func (s staticGalleryStore) Read(context.Context) (gallery.Row, error) { return s.raw, nil }
func (staticGalleryStore) Write(context.Context, gallery.Row, []gallery.Row, func() error) error {
	return os.ErrPermission
}

func verifyLedger(ctx context.Context, store ledger.GalleryStore) (map[string]any, error) {
	raw, err := ledger.NewGalleryDeltaLedger(store).Read(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"ok": true}
	for _, key := range []string{"albums", "items", "thumbnails"} {
		rows, ok := raw[key].(gallery.Row)
		if !ok {
			return nil, ledger.ErrDelta
		}
		result[key] = len(rows)
	}
	svc, err := gallery.NewService(gallery.Options{Store: staticGalleryStore{raw}})
	if err != nil {
		result["galleryLoad"] = "service_err"
		return result, nil
	}
	if err := svc.Load(ctx); err != nil {
		unknown := 0
		for k := range raw {
			switch k {
			case "tagCounter", "idCounter", "items", "albums", "thumbnails", "setting":
			default:
				unknown++
			}
		}
		_, hasSetting := raw["setting"]
		result["galleryLoad"] = err.Error()
		result["topKeyCount"] = len(raw)
		result["unknownTopKeys"] = unknown
		result["hasSetting"] = hasSetting
		result["settingNil"] = raw["setting"] == nil
		var badAlbums, badItems int
		if al, ok := raw["albums"].(gallery.Row); ok {
			for id, v := range al {
				m, ok := v.(gallery.Row)
				if !ok || id == "" || m["id"] == nil {
					badAlbums++
				} else if sid, ok := m["id"].(string); !ok || sid != id {
					badAlbums++
				}
			}
		}
		if it, ok := raw["items"].(gallery.Row); ok {
			for id, v := range it {
				m, ok := v.(gallery.Row)
				if !ok || id == "" || m["id"] == nil {
					badItems++
				} else if sid, ok := m["id"].(string); !ok || sid != id {
					badItems++
				}
			}
		}
		result["badAlbums"] = badAlbums
		result["badItems"] = badItems
		result["tagCounterType"] = typeName(raw["tagCounter"])
		result["idCounterType"] = typeName(raw["idCounter"])
		result["settingType"] = typeName(raw["setting"])
		return result, nil
	}
	return result, nil
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "nil"
	case string:
		return "string"
	case json.Number:
		return "json.Number"
	case float64:
		return "float64"
	case int64:
		return "int64"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case bool:
		return "bool"
	default:
		return "other"
	}
}

type galleryDisk string

func (d galleryDisk) NewStage(r io.Reader, size int64) (gallery.Stage, error) {
	// Gallery requires a known size; zero means unknown to the KSS engine.
	if size <= 0 {
		return nil, os.ErrInvalid
	}
	stage, err := ledger.NewFileStage(string(d), r, ledger.BlobInfo{Size: size})
	if err != nil {
		return nil, err
	}
	return stage, nil
}

var journalID = regexp.MustCompile("^[a-f0-9]{64}$")

func (d galleryDisk) OpenJournal(id string) (gallery.Journal, error) {
	if !journalID.MatchString(id) {
		return nil, ledger.ErrJournal
	}
	dir := filepath.Join(string(d), "stream-journals")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return nil, ledger.ErrJournal
	}
	path := filepath.Join(dir, id+".journal")
	j, err := ledger.OpenStreamJournal(path)
	if err != nil {
		return nil, err
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		j.Close()
		return nil, ledger.ErrJournal
	}
	return &galleryJournal{StreamJournal: j, id: id, path: path, info: info}, nil
}

type galleryJournal struct {
	*ledger.StreamJournal
	id, path string
	info     os.FileInfo
}

func (j *galleryJournal) Last() ([]byte, error) {
	record, err := j.Load()
	if err != nil || record == nil {
		return nil, err
	}
	if record.OperationID != j.id {
		return nil, ledger.ErrJournal
	}
	return ledger.WireJSON(record)
}

// Gallery compares canonical record bytes; StreamJournal's CAS compares the
// checksum of the previous record and verifies the entire chain under lock.
func (j *galleryJournal) Append(previous, next []byte) error {
	var prev, record ledger.JournalRecord
	if previous != nil {
		if err := json.Unmarshal(previous, &prev); err != nil {
			return ledger.ErrJournal
		}
		canonical, err := ledger.WireJSON(prev.Seal())
		if err != nil || !bytes.Equal(previous, canonical) {
			return ledger.ErrJournal
		}
	}
	if err := json.Unmarshal(next, &record); err != nil || record.OperationID != j.id {
		return ledger.ErrJournal
	}
	canonical, err := ledger.WireJSON(record)
	if err != nil || !bytes.Equal(next, canonical) {
		return ledger.ErrJournal
	}
	return j.Fsync(record, prev.Checksum)
}

func (j *galleryJournal) Remove() error {
	dir, err := os.OpenFile(filepath.Dir(j.path), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	current, err := os.Lstat(j.path)
	if err != nil || !os.SameFile(current, j.info) {
		return ledger.ErrJournal
	}
	if err = os.Remove(j.path); err != nil {
		return err
	}
	return dir.Sync()
}

// GalleryReadiness is safe to expose in trusted admin diagnostics.
type GalleryReadiness = gallery.Readiness

func (s *Server) GalleryReadiness() GalleryReadiness {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.protocols.gallery.Readiness()
}

// ReinitGallery is for explicit trusted host action, never a status request.
func (s *Server) ReinitGallery() GalleryReadiness {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.protocols.gallery.Reinit()
}

// Only transparent host wrappers around OneDrive's verified session uploader
// can attest to a completed provider-side content readback.
func (g galleryProvider) VerifiedUploadReadback() bool {
	p := g.StorageProvider
	if store, ok := p.(*cloudStore); ok {
		p = store.StorageProvider
	}
	if cache, ok := p.(*cachedProvider); ok {
		p = cache.StorageProvider
	}
	_, ok := p.(*onedrive.Client)
	return ok
}

type galleryBlobs struct {
	*ledger.BlobEngine
	store ledger.GalleryStore
}

// Check the physical object as well as the index without downloading a full
// preview. Hosts without ranged reads can still use the validated index.
func (b galleryBlobs) PreviewExists(ctx context.Context, info ledger.BlobInfo) bool {
	ranges, ok := b.store.(ledger.BlobRangeStore)
	if !ok {
		return true
	}
	path, err := ledger.BlobPath(info.SHA1)
	if err != nil {
		return false
	}
	r, err := ranges.OpenBlobRange(ctx, path, 0, 0)
	if err != nil || r == nil {
		return false
	}
	var one [1]byte
	_, err = io.ReadFull(r, one[:])
	return r.Close() == nil && err == nil
}
