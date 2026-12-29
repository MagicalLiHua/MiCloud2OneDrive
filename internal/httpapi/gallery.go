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
)

func newGallery(cfg config.Config, p provider.StorageProvider, store ledger.GalleryStore, blobs *ledger.BlobEngine, reader gallery.AlbumReader) (*gallery.Service, error) {
	// A map of cloud pins alone cannot prove that native sync is enabled.
	// Do not synthesize a native inventory from HTTP fields or cloud state.
	cfg.ApplyDefaults()
	if cfg.Gallery.Mode == "steady" && (p == nil || !galleryReady(cfg.DataDir, reader)) {
		cfg.Gallery.Mode = "off"
	}
	// Even the 10 MiB network profile must not turn a 9 MiB video into
	// one in-memory chunk. Keep the streaming window aligned.
	if p != nil && cfg.Gallery.Mode == "steady" {
		p = galleryProvider{StorageProvider: p, dir: cfg.DataDir, reader: reader, defaultChunk: cfg.NetDial.ChunkBytes}
		cfg.NetDial.ChunkBytes = galleryWindow
	}
	disk := galleryDisk(cfg.DataDir)
	return gallery.NewService(gallery.Options{
		Config:      cfg,
		Provider:    p,
		Store:       ledger.NewGalleryDeltaLedger(store),
		AlbumReader: reader,
		Stages:      disk,
		Journals:    disk,
		Intents:     ledger.NewSteadyIntent(cfg.DataDir),
		StoreThumbnail: func(ctx context.Context, id, resolution string, data []byte, sha, md string) (string, error) {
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
		},
	})
}

// Local readiness check. Gallery re-reads and validates the full pin map,
// native album binding and independent root before authorizing each write.
func galleryPinsReady(dir string) bool {
	if _, err := gallery.ReadSteadyRoot(dir); err != nil {
		return false
	}
	raw, err := config.ReadPrivateFile(filepath.Join(dir, "gallery-albums.json"), 8<<20)
	if err != nil {
		return false
	}
	v, err := gallery.ParseUniqueJSON(raw)
	doc, _ := v.(gallery.Row)
	albums, _ := doc["albums"].(gallery.Row)
	published, _ := doc["published"].(gallery.Row)
	return err == nil && len(doc) == 3 && doc["version"] == json.Number("1") && albums != nil && published != nil
}

// verifyLedger replays the durable head and its referenced bytes in place.
// In particular, do not turn a missing or orphaned head into a new ledger.
func verifyLedger(ctx context.Context, store ledger.GalleryStore) (map[string]any, error) {
	state, err := ledger.NewGalleryDeltaLedger(store).Read(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"ok": true}
	for _, key := range []string{"albums", "items", "thumbnails"} {
		rows, ok := state[key].(gallery.Row)
		if !ok {
			return nil, ledger.ErrDelta
		}
		result[key] = len(rows)
	}
	return result, nil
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
