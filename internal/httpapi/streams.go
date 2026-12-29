package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
	"github.com/huali/m2od/internal/provider/onedrive"
)

func streamError(w http.ResponseWriter, err error) {
	var blob *ledger.BlobError
	var remote *provider.Error
	switch {
	case errors.Is(err, fs.ErrNotExist):
		respond(w, state.Error(404, "NOT_FOUND"))
	case errors.As(err, &blob):
		respond(w, state.Error(blob.Code, blob.Reason))
	case errors.As(err, &remote):
		respond(w, state.Failed(remote))
	default:
		respond(w, state.Error(502, "STORAGE_UNAVAILABLE"))
	}
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	base, id, _ := strings.Cut(path[1:], "/")
	if base == "kss" {
		verb, rest, _ := strings.Cut(id, "/")
		base, id = base+"/"+verb, rest
	}
	if id == "" || strings.Contains(id, "/") || len(id) > 128 {
		respond(w, state.Error(404, "NOT_FOUND"))
		return
	}
	if base == "kss/upload" && (r.Method == "PUT" || r.Method == "POST") {
		s.upload(w, r, id)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		respond(w, state.Error(405, "METHOD_NOT_ALLOWED"))
		return
	}
	if len(r.Header.Values("Range")) > 1 {
		respond(w, state.Error(416, "INVALID_RANGE"))
		return
	}
	switch base {
	case "kss/download":
		diag := &streamDiagnostic{ResponseWriter: w, route: "kss", stage: "open", mode: "adaptive", length: -1}
		defer diag.log(s)
		w = diag
		d, err := s.blobs.engine.OpenDownload(r.Context(), id, r.Header.Get("Range"))
		if err != nil {
			streamError(w, err)
			return
		}
		defer d.Close()
		diag.send(r, d, "application/octet-stream", d.Meta.Size, d.Start, d.End)
	case "cloudpier-content", "cloudpier-thumb":
		s.galleryContent(w, r, id, base == "cloudpier-thumb")
	default:
		respond(w, state.Error(404, "NOT_FOUND"))
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, id string) {
	if r.ContentLength > config.HardMaxFile {
		respond(w, state.Error(413, "BODY_TOO_LARGE"))
		return
	}
	var receipt any
	if g := s.protocols.gallery; g.HasUpload(id) {
		v, err := g.AcceptUploadStream(r.Context(), id, r.ContentLength, r.Body)
		if err != nil {
			respond(w, state.Error(409, "GALLERY_UPLOAD_REJECTED"))
			return
		}
		receipt = v
	} else {
		if pin, ok := s.blobs.mediaPins.Load(id); ok {
			if err := s.protocols.media.CheckUpload(pin.(state.Upload), r.ContentLength); err != nil {
				respond(w, state.Error(409, "NOTE_MEDIA_REJECTED"))
				return
			}
		}
		v, err := s.blobs.engine.AcceptUploadStream(r.Context(), id, r.Body)
		if err != nil {
			streamError(w, err)
			return
		}
		s.blobs.mediaPins.Delete(id)
		receipt = v
	}
	respond(w, state.Response{StatusCode: 200, Body: state.M{"result": "ok", "code": 0, "data": receipt}})
}

func writeSpan(w http.ResponseWriter, r *http.Request, body io.Reader, kind string, total, start, end int64) {
	code := 200
	if r.Header.Get("Range") != "" {
		code = 206
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	}
	n := end - start + 1
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", kind)
	w.WriteHeader(code)
	if r.Method != "HEAD" && n > 0 {
		if _, err := io.CopyN(w, body, n); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

const maxThumbnailBytes = 2 << 20

func identityContent(h map[string]string) bool {
	enc := h["Content-Encoding"]
	return enc == "" || strings.EqualFold(enc, "identity")
}

func validLength(h map[string]string, size int64) bool {
	v := h["Content-Length"]
	return v == "" || v == strconv.FormatInt(size, 10)
}

// Hold the last byte until EOF is confirmed. CopyN alone would silently
// truncate a longer chunked representation and report a successful transfer.
type exactMediaReader struct {
	src  io.Reader
	left int64
}

func (r *exactMediaReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.left < 0 {
		return 0, io.EOF
	}
	if r.left > 1 {
		n, err := r.src.Read(p[:min(int64(len(p)), r.left-1)])
		r.left -= int64(n)
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	n, err := io.ReadFull(r.src, p[:r.left])
	if err != nil {
		return 0, io.ErrUnexpectedEOF
	}
	var extra [1]byte
	if _, err := io.ReadFull(r.src, extra[:]); err != io.EOF {
		return 0, errStorage
	}
	r.left = -1
	return n, io.EOF
}

func thumbnailSize(size string) string {
	switch size {
	case "small", "large":
		return size
	}
	return "medium"
}

func thumbnailType(data []byte) string {
	switch http.DetectContentType(data) {
	case "image/jpeg":
		return "image/jpeg"
	case "image/png":
		return "image/png"
	case "image/webp":
		return "image/webp"
	}
	return ""
}

func mediaType(kind string) string {
	if typ, _, err := mime.ParseMediaType(kind); err == nil && (strings.HasPrefix(typ, "video/") || strings.HasPrefix(typ, "image/")) {
		return typ
	}
	return "application/octet-stream"
}

func matchesSHA1(data []byte, sha string) bool {
	return strings.EqualFold(fmt.Sprintf("%x", sha1.Sum(data)), sha)
}

// Quoted components prevent collisions even for IDs and tags containing
// delimiters. The LRU hashes this key; it is never a diagnostic field.
func mediaKey(name, drive, variant string, ref gallery.ContentRef, etag string) string {
	return fmt.Sprintf("media-v2:%q:%q:%q:%q:%d:%q:%q", name, drive, variant, ref.ItemID, ref.Size, etag, ref.SHA1)
}

type streamDiagnostic struct {
	http.ResponseWriter
	route, stage, mode string
	thumb, reuse       bool
	status             int
	length             int64
}

func (d *streamDiagnostic) WriteHeader(code int) {
	d.status = code
	d.ResponseWriter.WriteHeader(code)
}
func (d *streamDiagnostic) log(s *Server) {
	if s.log != nil {
		s.log.Printf("stream stage=%s status=%d route=%s thumb=%t reuse=%t mode=%s length=%d", d.stage, d.status, d.route, d.thumb, d.reuse, d.mode, d.length)
	}
}
func (d *streamDiagnostic) send(r *http.Request, body io.Reader, kind string, total, start, end int64) {
	d.stage = "transfer"
	d.length = end - start + 1
	writeSpan(d, r, body, kind, total, start, end)
	d.stage = "complete"
}

func (s *Server) galleryContent(w http.ResponseWriter, r *http.Request, id string, thumb bool) {
	d := &streamDiagnostic{ResponseWriter: w, route: "gallery", stage: "resolve", mode: "single", thumb: thumb, length: -1}
	defer d.log(s)
	w = d
	ctx := r.Context()
	remote := s.rt.provider
	if thumb && remote.Name() != "onedrive" {
		streamError(w, fs.ErrNotExist)
		return
	}
	ref, err := s.protocols.gallery.ResolveProviderItem(ctx, id)
	if err != nil {
		streamError(w, err)
		return
	}
	d.reuse = ref.Reuse != nil
	span := r.Header.Get("Range")
	upstream := span
	variant := "original"
	if thumb {
		// Always read the bounded preview as a whole. This permits checking the
		// type and total even for a suffix request, then slicing it locally.
		variant = thumbnailSize(r.URL.Query().Get("size"))
		ctx = context.WithValue(ctx, thumbnailRequest{}, variant)
		upstream = ""
	} else if d.reuse {
		upstream = "" // restored JPEG offsets do not address the remote object
	} else if ref.Size >= 4<<20 {
		d.mode = "adaptive"
	}
	if d.mode == "single" {
		ctx = onedrive.WithSingleStream(ctx)
	}
	lru := s.rt.mediaLRU
	cacheKey := ""
	cacheable := r.Method == http.MethodGet && span == "" && lru != nil && (thumb || !d.reuse && ref.Size > 0 && ref.Size <= maxMediaCacheItem && len(ref.SHA1) == sha1.Size*2)
	if cacheable {
		// ContentRef has no version tag. Bind cache hits to current parent item
		// metadata, not a gallery row ID or the CDN's unrelated thumbnail ETag.
		if item, pe := remote.StatByID(ctx, ref.ItemID); pe == nil && item.ItemID == ref.ItemID && !item.IsFolder && item.ETag != "" {
			cacheKey = mediaKey(remote.Name(), item.DriveID, variant, ref, item.ETag)
			if data, meta, ok := lru.Get(cacheKey); ok {
				kind := mediaType(meta.ContentType)
				valid := false
				if thumb {
					kind = thumbnailType(data)
					valid = len(data) <= maxThumbnailBytes && kind != ""
				} else {
					valid = int64(len(data)) == ref.Size && matchesSHA1(data, ref.SHA1)
				}
				if valid {
					d.mode = "cache"
					d.send(r, bytes.NewReader(data), kind, meta.Size, 0, meta.Size-1)
					return
				}
			}
		}
	}
	d.stage = "open"
	body, status, h, e := remote.OpenContent(ctx, ref.ItemID, upstream)
	if e != nil {
		streamError(w, e)
		return
	}
	defer body.Close()
	d.stage = "validate"
	if !identityContent(h) || (status != 200 && (status != 206 || upstream == "")) {
		streamError(w, errStorage)
		return
	}
	var source io.Reader = body
	total := ref.Size
	kind := mediaType(ref.MIME)
	switch {
	case thumb:
		if v := h["Content-Length"]; v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || n > maxThumbnailBytes {
				streamError(w, errStorage)
				return
			}
		}
		data, err := io.ReadAll(io.LimitReader(body, maxThumbnailBytes+1))
		total = int64(len(data))
		if err != nil || total == 0 || total > maxThumbnailBytes || !validLength(h, total) {
			streamError(w, errStorage)
			return
		}
		kind = thumbnailType(data)
		if kind == "" {
			// Other native image formats can pass through, but never enter the LRU.
			kind = mediaType(h["Content-Type"])
			possibleOriginal := total == ref.Size && strings.HasPrefix(mediaType(ref.MIME), "video/")
			if possibleOriginal || !strings.HasPrefix(kind, "image/") || strings.HasPrefix(http.DetectContentType(data), "video/") {
				streamError(w, errStorage)
				return
			}
		} else if cacheKey != "" {
			putMediaCache(lru, cacheKey, kind, h["ETag"], data)
		}
		source = bytes.NewReader(data)
	case d.reuse:
		raw, err := io.ReadAll(io.LimitReader(body, gallery.MaxReuseBytes+1))
		if err != nil || len(raw) > gallery.MaxReuseBytes || !validLength(h, int64(len(raw))) {
			streamError(w, errStorage)
			return
		}
		data, err := gallery.RestoreJPEG(raw, ref.Reuse, ref.SHA1)
		if err != nil || int64(len(data)) != total {
			streamError(w, errStorage)
			return
		}
		source = bytes.NewReader(data)
	default:
		if total < 0 {
			if status == 206 {
				_, size, _ := strings.Cut(h["Content-Range"], "/")
				total, err = strconv.ParseInt(size, 10, 64)
			} else {
				total, err = strconv.ParseInt(h["Content-Length"], 10, 64)
			}
		}
		if err != nil || total < 0 || status == 200 && !validLength(h, total) {
			streamError(w, errStorage)
			return
		}
		if cacheable || span == "" && r.Method == http.MethodGet && h["Content-Length"] == "" && total <= maxMediaCacheItem {
			data, err := io.ReadAll(io.LimitReader(body, total+1))
			if err != nil || int64(len(data)) != total || ref.SHA1 != "" && !matchesSHA1(data, ref.SHA1) {
				streamError(w, errStorage)
				return
			}
			if cacheKey != "" {
				putMediaCache(lru, cacheKey, kind, h["ETag"], data)
			}
			source = bytes.NewReader(data)
		}
	}
	start, end := int64(0), total-1
	if span != "" {
		start, end, err = ledger.ParseRange(span, total)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			streamError(w, err)
			return
		}
		if status == 206 {
			if h["Content-Range"] != fmt.Sprintf("bytes %d-%d/%d", start, end, total) || !validLength(h, end-start+1) {
				streamError(w, errStorage)
				return
			}
		} else if r.Method != http.MethodHead {
			if _, err := io.CopyN(io.Discard, source, start); err != nil {
				streamError(w, errStorage)
				return
			}
		}
	}
	if span == "" || status == 206 {
		source = &exactMediaReader{src: source, left: end - start + 1}
	}
	d.send(r, source, kind, total, start, end)
}
