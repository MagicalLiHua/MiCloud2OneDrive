package notes

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Blob = state.Blob
type Session = state.Session
type Upload = state.Upload
type BlobStore interface {
	state.Uploader
	FindVerified(ctx context.Context, sha1 string, size int64) (Blob, error)
	OpenUncached(ctx context.Context, blob Blob) (io.ReadCloser, error)
}

const maxBytes = 64 << 20
const mediaDoc = "notes/media.json"

var shaPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
var mimePattern = regexp.MustCompile(`^(image|audio)/[a-zA-Z0-9.+_-]+$`)
var kinds = map[string]string{"note_img": "i", "note_rec": "r"}

var unavailable = errors.New("ATTACHMENT_NOT_READY")

func mediaFailure(e error) Response {
	if errors.Is(e, paused) {
		return state.Error(503, "NOTE_MEDIA_PAUSED")
	}
	return state.Error(409, "ATTACHMENT_NOT_READY")
}

var paused = errors.New("NOTE_MEDIA_PAUSED")

type MediaItem struct {
	Type, SHA1 string
	Size       int64
}

func (i MediaItem) valid() bool {
	return kinds[i.Type] != "" && shaPattern.MatchString(i.SHA1) && i.Size > 0 && i.Size <= maxBytes
}

func (i MediaItem) id() string { return "nm_" + kinds[i.Type] + "_" + i.SHA1 }

// An invalid or absent owner manifest supplied to NewMediaWindow is closed.
// Use a nil Window only for unrestricted local test stores.
type MediaWindow struct {
	mu              sync.Mutex
	start, deadline time.Time
	allow           map[MediaItem]bool
	permit          func() bool
}

func NewMediaWindow(items []MediaItem, expiresAt int64, permit func() bool) *MediaWindow {
	now := time.Now()
	w := &MediaWindow{start: now, permit: permit}
	if expiresAt <= now.UnixMilli() || expiresAt > now.UnixMilli()+1800000 || len(items) < 1 || len(items) > 4 {
		return w
	}
	allow := map[MediaItem]bool{}
	for _, item := range items {
		if !item.valid() || allow[item] {
			return w
		}
		allow[item] = true
	}
	w.allow = allow
	w.deadline = now.Add(time.Duration(expiresAt-now.UnixMilli()) * time.Millisecond)
	return w
}

func (w *MediaWindow) allowed(item MediaItem) bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if now.UnixMilli() < w.start.UnixMilli() || now.UnixMilli() >= w.deadline.UnixMilli() || !now.Before(w.deadline) || w.permit != nil && !w.permit() {
		w.allow = nil
	}
	if item.SHA1 != "" {
		return w.allow[item]
	}
	for i := range w.allow {
		if i.Type == item.Type {
			return true
		}
	}
	return false
}

type NoteMedia struct {
	Store  provider.StorageProvider
	Blobs  BlobStore
	Window *MediaWindow
}

// CheckUpload is for the KSS PUT adapter, using the trusted session pin.
func (h *NoteMedia) CheckUpload(pin Upload, length int64) error {
	kind, ok := strings.CutPrefix(pin.Scope, "note-media:")
	if !ok {
		return nil
	}
	item := MediaItem{kind, pin.SHA1, pin.Size}
	if !item.valid() || !h.Window.allowed(item) {
		return paused
	}
	if length != item.Size {
		return errors.New("SIZE_MISMATCH")
	}
	return nil
}

func encrypted(p obj) bool {
	for _, key := range []string{"encryptInfo", "encryptionInfo", "encryptType", "encryption", "encrypted", "isEncrypted"} {
		if state.Has(p, key) {
			return true
		}
	}
	return false
}

func (h *NoteMedia) prove(ctx context.Context, item MediaItem, blobID string) error {
	if !item.valid() || blobID != "fid_"+item.SHA1[:24] || h.Blobs == nil {
		return unavailable
	}
	b, e := h.Blobs.FindVerified(ctx, item.SHA1, item.Size)
	if e != nil || b.FileID != blobID || b.SHA1 != item.SHA1 || b.Size != item.Size {
		return unavailable
	}
	stream, e := h.Blobs.OpenUncached(ctx, b)
	if e != nil || stream == nil {
		return unavailable
	}
	defer stream.Close()
	digest := sha1.New()
	n, e := io.Copy(digest, io.LimitReader(stream, b.Size+1))
	if e != nil || n != b.Size || hex.EncodeToString(digest.Sum(nil)) != b.SHA1 {
		return unavailable
	}
	return nil
}

func manifestItem(row obj) (MediaItem, string) {
	if !state.Count(row["size"]) {
		return MediaItem{}, ""
	}
	return MediaItem{state.Text(row["type"]), state.Text(row["sha1"]), state.Int(row["size"])}, state.Text(row["blobId"])
}

func (h *NoteMedia) attach(ctx context.Context, kind string, b Blob, existed bool) Response {
	item := MediaItem{kind, b.SHA1, b.Size}
	if !h.Window.allowed(item) {
		return mediaFailure(paused)
	}
	if h.prove(ctx, item, b.FileID) != nil {
		return mediaFailure(unavailable)
	}
	return state.With(ctx, h.Store, mediaDoc, obj{"files": obj{}}, func(doc obj) (Response, bool) {
		if !h.Window.allowed(item) {
			return mediaFailure(paused), false
		}
		files := state.Map(doc["files"])
		id := item.id()
		row, found := files[id]
		if found {
			prev, blobID := manifestItem(state.Map(row))
			if prev != item || blobID != b.FileID {
				return mediaFailure(unavailable), false
			}
		} else {
			files[id] = obj{"type": kind, "blobId": b.FileID, "sha1": b.SHA1, "size": b.Size}
		}
		data := obj{"fileId": id, "type": kind, "sha1": b.SHA1, "size": b.Size}
		if existed {
			data["existed"] = true
		}
		return state.OK(data), !found
	})
}

type reference struct {
	id, kind, digest string
	size             int64
}

func (h *NoteMedia) verify(ctx context.Context, refs []reference, origin string) Response {
	if len(refs) == 0 {
		return state.OK(obj{})
	}
	return state.With(ctx, h.Store, mediaDoc, obj{"files": obj{}}, func(doc obj) (Response, bool) {
		files := state.Map(doc["files"])
		verified := map[string]bool{}
		var data obj
		for _, ref := range refs {
			item, blobID := manifestItem(state.Map(files[ref.id]))
			if !item.valid() || item.id() != ref.id || item.Type != ref.kind || ref.digest != "" && item.SHA1 != ref.digest || ref.size != 0 && item.Size != ref.size {
				return mediaFailure(unavailable), false
			}
			if !verified[ref.id] {
				if h.prove(ctx, item, blobID) != nil {
					return mediaFailure(unavailable), false
				}
				verified[ref.id] = true
			}
			data = obj{"downloadUrl": origin + "/kss/download/" + blobID, "sha1": item.SHA1, "size": item.Size}
		}
		return state.OK(data), false
	})
}

func (h *NoteMedia) CheckNotes(ctx context.Context, entries []obj) error {
	var refs []reference
	for _, entry := range entries {
		if entry["status"] == "deleted" || entry["type"] == "folder" {
			continue
		}
		data := state.Map(entry["setting"])["data"]
		if data == nil {
			continue
		}
		rows := state.Array(data)
		if rows == nil || len(rows) > 128 {
			return unavailable
		}
		for _, v := range rows {
			ref := state.Map(v)
			mime, _ := ref["mimeType"].(string)
			digest, _ := ref["digest"].(string)
			id, _ := ref["fileId"].(string)
			if encrypted(ref) || !mimePattern.MatchString(mime) || !shaPattern.MatchString(digest) || id == "" {
				return unavailable
			}
			kind := "note_img"
			if strings.HasPrefix(mime, "audio/") {
				kind = "note_rec"
			}
			refs = append(refs, reference{id: id, kind: kind, digest: digest})
		}
	}
	if h.verify(ctx, refs, "").StatusCode != 200 {
		return unavailable
	}
	return nil
}

func (h *NoteMedia) CheckTodo(ctx context.Context, rec obj) error {
	if rec["status"] == "deleted" || rec["type"] == "sort" {
		return nil
	}
	content := state.Map(rec["contentJson"])
	ref := reference{kind: "note_rec"}
	for _, row := range []obj{rec, content, state.Map(content["entity"])} {
		if encrypted(row) {
			return unavailable
		}
		if v := row["audioFileField"]; v != nil && v != "" {
			id, ok := v.(string)
			if !ok || ref.id != "" && id != ref.id {
				return unavailable
			}
			ref.id = id
		}
		if v := row["audioFileSize"]; v != nil {
			if !state.Count(v) {
				return unavailable
			}
			if size := state.Int(v); size > 0 {
				if ref.size != 0 && size != ref.size {
					return unavailable
				}
				ref.size = size
			}
		}
	}
	if ref.id == "" && ref.size == 0 {
		return nil
	}
	if ref.id == "" || h.verify(ctx, []reference{ref}, "").StatusCode != 200 {
		return unavailable
	}
	return nil
}

func (h *NoteMedia) Handle(ctx context.Context, method, pathname string, p obj, origin string) (Response, bool) {
	sub, ok := strings.CutPrefix(pathname, "/local/note-media/")
	if !ok {
		return Response{}, false
	}
	kind, _ := p["type"].(string)
	if kinds[kind] == "" || encrypted(p) {
		return state.Error(422, "UNSUPPORTED_MEDIA"), true
	}
	scope := "note-media:" + kind
	switch method + " " + sub {
	case "GET policy":
		return state.OK(obj{"active": h.Window.allowed(MediaItem{Type: kind})}), true
	case "POST request":
		sha, _ := p["sha1"].(string)
		size, valid := state.Number(p["size"])
		item := MediaItem{kind, strings.ToLower(sha), int64(size)}
		if !valid || float64(item.Size) != size || !item.valid() {
			return state.Error(422, "INVALID_MEDIA"), true
		}
		if !h.Window.allowed(item) {
			return mediaFailure(paused), true
		}
		if h.Blobs == nil {
			return mediaFailure(unavailable), true
		}
		sess, e := h.Blobs.CreateUploadSession(ctx, Upload{Scope: scope, SHA1: item.SHA1, Size: item.Size})
		if e != nil {
			return state.Error(503, "UPLOAD_UNAVAILABLE"), true
		}
		if sess.Deduplicated {
			if sess.Blob.SHA1 != item.SHA1 || sess.Blob.Size != item.Size {
				return mediaFailure(unavailable), true
			}
			return h.attach(ctx, kind, sess.Blob, true), true
		}
		if sess.UploadID == "" {
			return mediaFailure(unavailable), true
		}
		return state.OK(obj{"existed": false, "uploadId": sess.UploadID, "uploadUrl": origin + "/kss/upload/" + sess.UploadID}), true
	case "POST commit":
		id, _ := p["uploadId"].(string)
		meta := p["commitMeta"]
		if id == "" || meta == nil || meta == "" || meta == false || h.Blobs == nil {
			return state.Error(409, "UPLOAD_NOT_READY"), true
		}
		if !h.Window.allowed(MediaItem{Type: kind}) {
			return mediaFailure(paused), true
		}
		b, e := h.Blobs.CommitUpload(ctx, id, meta, scope)
		if e != nil {
			return state.Error(409, "UPLOAD_NOT_READY"), true
		}
		return h.attach(ctx, kind, b, false), true
	case "GET storage":
		id, _ := p["fileId"].(string)
		return h.verify(ctx, []reference{{id: id, kind: kind}}, origin), true
	}
	return state.Error(404, "unknown local media operation"), true
}
