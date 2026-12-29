package httpapi

import (
	"bytes"
	"context"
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
		d, err := s.blobs.engine.OpenDownload(r.Context(), id, r.Header.Get("Range"))
		if err != nil {
			streamError(w, err)
			return
		}
		defer d.Close()
		writeSpan(w, r, d, "application/octet-stream", d.Meta.Size, d.Start, d.End)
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

func (s *Server) galleryContent(w http.ResponseWriter, r *http.Request, id string, thumb bool) {
	ctx := r.Context()
	ref, err := s.protocols.gallery.ResolveProviderItem(ctx, id)
	if err != nil {
		streamError(w, err)
		return
	}
	span := r.Header.Get("Range")
	upstream := span
	cacheKey := ""
	if r.Method == "GET" && span == "" && s.rt.mediaLRU != nil {
		if thumb {
			sz := r.URL.Query().Get("size")
			if sz == "" {
				sz = "medium"
			}
			cacheKey = "thumb:" + sz + ":" + id
		} else if ref.Reuse == nil && ref.Size > 0 && ref.Size <= maxMediaCacheItem {
			cacheKey = "content:" + id + ":" + ref.SHA1
		}
		if cacheKey != "" {
			if cached, meta, ok := s.rt.mediaLRU.Open(cacheKey); ok {
				defer cached.Close()
				kind := meta.ContentType
				if typ, _, err := mime.ParseMediaType(kind); err == nil && (strings.HasPrefix(typ, "video/") || strings.HasPrefix(typ, "image/")) {
					kind = typ
				} else if ref.MIME != "" {
					kind = ref.MIME
				} else {
					kind = "application/octet-stream"
				}
				writeSpan(w, r, cached, kind, meta.Size, 0, meta.Size-1)
				return
			}
		}
	}
	if thumb {
		ctx = context.WithValue(ctx, thumbnailRequest{}, r.URL.Query().Get("size"))
		ctx = onedrive.WithSingleStream(ctx)
	} else if ref.Reuse != nil {
		// A byte range in the restored JPEG does not address the remote object.
		upstream = ""
		ctx = onedrive.WithSingleStream(ctx)
	} else if ref.Size >= 0 && ref.Size < 4<<20 {
		ctx = onedrive.WithSingleStream(ctx)
	}
	body, status, h, e := s.rt.provider.OpenContent(ctx, ref.ItemID, upstream)
	if e != nil {
		streamError(w, e)
		return
	}
	defer body.Close()
	var source io.Reader = body
	total := ref.Size
	kind := ref.MIME
	if thumb {
		total = -1
		kind = h["Content-Type"]
	}
	if typ, _, err := mime.ParseMediaType(kind); err == nil && (strings.HasPrefix(typ, "video/") || strings.HasPrefix(typ, "image/")) {
		kind = typ
	} else {
		kind = "application/octet-stream"
	}
	if !thumb && ref.Reuse != nil {
		remote, err := io.ReadAll(io.LimitReader(body, gallery.MaxReuseBytes+1))
		if err != nil || status != 200 || len(remote) > gallery.MaxReuseBytes {
			streamError(w, errStorage)
			return
		}
		data, err := gallery.RestoreJPEG(remote, ref.Reuse, ref.SHA1)
		if err != nil || int64(len(data)) != total {
			streamError(w, errStorage)
			return
		}
		source = bytes.NewReader(data)
	} else {
		// Thumbnails have their own size. Verify upstream partial responses
		// against the selected representation before sending any bytes.
		if status == 206 {
			_, size, ok := strings.Cut(h["Content-Range"], "/")
			n, err := strconv.ParseInt(size, 10, 64)
			if !ok || err != nil || n <= 0 || total >= 0 && n != total || span == "" {
				streamError(w, errStorage)
				return
			}
			total = n
		} else if h["Content-Length"] != "" {
			n, err := strconv.ParseInt(h["Content-Length"], 10, 64)
			if err != nil || n < 0 || total >= 0 && n != total {
				streamError(w, errStorage)
				return
			}
			total = n
		} else if thumb {
			data, err := io.ReadAll(io.LimitReader(body, (2<<20)+1))
			if err != nil {
				streamError(w, errStorage)
				return
			}
			total = int64(len(data))
			source = bytes.NewReader(data)
		}
		if cacheKey != "" && status == 200 && total > 0 && total <= maxMediaCacheItem && !(thumb && total > 2<<20) {
			data, err := io.ReadAll(io.LimitReader(source, maxMediaCacheItem+1))
			if err != nil || int64(len(data)) != total {
				streamError(w, errStorage)
				return
			}
			putMediaCache(s.rt.mediaLRU, cacheKey, kind, h["ETag"], data)
			source = bytes.NewReader(data)
		}
	}
	if total < 0 || thumb && total > 2<<20 {
		streamError(w, errStorage)
		return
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
			if h["Content-Range"] != fmt.Sprintf("bytes %d-%d/%d", start, end, total) || (h["Content-Length"] != "" && h["Content-Length"] != strconv.FormatInt(end-start+1, 10)) {
				streamError(w, errStorage)
				return
			}
		} else if r.Method != "HEAD" {
			if _, err := io.CopyN(io.Discard, source, start); err != nil {
				streamError(w, errStorage)
				return
			}
		}
	}
	writeSpan(w, r, source, kind, total, start, end)
}
