// Package sfs implements the SoundRecorder namespace and file-v2 fallback.
package sfs

import (
	"context"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Response = state.Response
type Upload = state.Upload
type Session = state.Session
type Blob = state.Blob
type BlobStore interface {
	state.Uploader
	GetFile(context.Context, string) (Blob, error)
}

type obj = map[string]any

// Use one long-lived handler per store: uncommitted file IDs are reserved
// in memory only. The document lock also protects each namespace's drafts.
type Handler struct {
	Store  provider.StorageProvider
	Blobs  BlobStore
	spaces sync.Map
}

type namespace struct {
	reserved int64
	pending  map[string]draft
}

type draft struct {
	record obj
	known  func() bool
}

var validNS = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,48}$`)
var itemRoute = regexp.MustCompile(`^/file/([^/]+)/(storage|delete)$`)
var dirRoute = regexp.MustCompile(`^/dir/[^/]+/list$`)
var moveRoute = regexp.MustCompile(`^/id/[^/]+/move$`)

func format(rec obj) obj {
	out := maps.Clone(rec)
	delete(out, "_blobFileId")
	delete(out, "_commitId")
	mod := out["modify_time"]
	if mod == nil {
		mod = out["dateModified"]
	}
	// SoundRecorder parses this as a long, even for legacy rows.
	out["modify_time"] = max(0, state.Int(mod))
	return out
}

func list(files obj, sub string, p obj) Response {
	full := sub == "/" || sub == "/file"
	rows, last, next := state.Page(files, "tag", p["syncTag"], p["limit"], func(row obj) bool { return full || (row["status"] == "deleted") == (sub == "/removed") })
	for i, v := range rows {
		rows[i] = format(v)
	}
	data := obj{"content": rows, "files": rows, "lastPage": last, "syncTag": next}
	r := state.OK(data)
	if !full {
		now := time.Now().UnixMilli()
		data["list"], data["hasMore"], data["ts"], r.Body["ts"] = rows, !last, now, now
		data["latestSyncTime"] = state.Int(state.First(p["latestSyncTime"], now))
	}
	return r
}

func (h *Handler) Handle(ctx context.Context, method, pathname string, p obj, origin string) (Response, bool) {
	if strings.HasPrefix(pathname, "/mic/file/v2/") {
		if method == "GET" && pathname == "/mic/file/v2/user/full" {
			return state.OK(obj{"content": []any{}, "lastPage": true, "syncTag": state.Text(state.First(p["syncTag"], "0"))}), true
		}
		return state.Error(501, "UNSUPPORTED_FILE_ROUTE"), true
	}
	tail, ok := strings.CutPrefix(pathname, "/mic/sfs/v2/user/ns/")
	ns, rest, _ := strings.Cut(tail, "/")
	if !ok || ns == "" {
		return Response{}, false
	}
	if ns == "." || ns == ".." || !validNS.MatchString(ns) {
		return state.Error(400, "INVALID_SFS_NAMESPACE"), true
	}
	sub := "/" + rest
	initial := obj{"tagCounter": 0, "idCounter": 200000, "files": obj{}}
	r := state.With(ctx, h.Store, "sfs/"+ns+"/state.json", initial, func(doc obj) (Response, bool) {
		files := state.Map(doc["files"])
		match := itemRoute.FindStringSubmatch(sub)
		if method == "GET" {
			switch {
			case sub == "/quota":
				q, e := h.Store.Quota(ctx)
				if e != nil {
					return state.Failed(e), false
				}
				return state.OK(obj{"available": q.Remaining, "used": q.Used, "total": q.Total}), false
			case sub == "/" || sub == "/file" || sub == "/custom" || sub == "/removed" || dirRoute.MatchString(sub):
				return list(files, sub, p), false
			case match != nil && match[2] == "storage":
				return h.download(ctx, state.Map(files[match[1]]), origin), false
			}
		}
		if method == "POST" {
			switch {
			case sub == "/batchMove" || moveRoute.MatchString(sub):
				return state.Error(501, "SFS_MOVE_UNSUPPORTED"), false
			case sub == "/file/batchdelete" || match != nil && match[2] == "delete":
				return remove(doc, p, match)
			case sub == "/file" || sub == "/file/storage" || match != nil && match[2] == "storage":
				v, _ := h.spaces.LoadOrStore(ns, &namespace{pending: map[string]draft{}})
				space := v.(*namespace)
				doc["idCounter"] = max(space.reserved, state.Int(doc["idCounter"]))
				return h.upload(ctx, space, doc, ns, sub, match, p, origin)
			}
		}
		return state.Error(404, "unknown SFS route"), false
	})
	return r, true
}

func remove(doc, p obj, match []string) (Response, bool) {
	files := state.Map(doc["files"])
	var ids []any
	if match != nil {
		ids = []any{match[1]}
	} else {
		raw := state.First(state.Decode(p["ids"]), state.Object(p["data"])["ids"], p["ids"])
		ids = state.Array(raw)
		if ids == nil {
			for _, s := range strings.Split(state.Text(raw), ",") {
				if s = strings.TrimSpace(s); s != "" {
					ids = append(ids, s)
				}
			}
		}
	}
	deleted := []any{}
	for _, id := range ids {
		rec := state.Map(files[state.Text(id)])
		if rec == nil {
			continue
		}
		tag := state.Int(doc["tagCounter"]) + 1
		if tag > state.MaxSafe {
			return state.Corrupt(), false
		}
		doc["tagCounter"] = tag
		rec["tag"], rec["status"], rec["dateModified"] = tag, "deleted", time.Now().UnixMilli()
		if match != nil {
			return state.OK(obj{"content": format(rec)}), true
		}
		deleted = append(deleted, id)
	}
	if match != nil {
		return state.Error(404, "sfs file not found"), false
	}
	return state.OK(obj{"deleted": deleted}), len(deleted) > 0
}

func (h *Handler) download(ctx context.Context, rec obj, origin string) Response {
	id := state.Text(rec["_blobFileId"])
	if id == "" {
		return state.Error(404, "sfs file not found")
	}
	if h.Blobs == nil {
		return state.Error(503, "BLOB_UNAVAILABLE")
	}
	b, e := h.Blobs.GetFile(ctx, id)
	if e != nil || b.FileID == "" {
		return state.Error(404, "blob not found")
	}
	url := origin + "/kss/download/" + id
	kss := obj{"downloadUrl": url, "sha1": b.SHA1, "md5": b.MD5, "size": b.Size, "block_urls": []string{url}, "file_meta": id}
	return state.OK(obj{"kss": kss, "storage": obj{"kss": kss}, "sha1": b.SHA1, "size": b.Size})
}

func (h *Handler) upload(ctx context.Context, space *namespace, doc obj, ns, sub string, match []string, p obj, origin string) (Response, bool) {
	outer := state.Object(p["data"])
	if outer == nil {
		outer = p
	}
	kss := state.Object(outer["kss"])
	if kss == nil {
		kss = obj{}
	}
	ids := []any{outer["upload_id"], outer["uploadId"], p["upload_id"], p["uploadId"], kss["file_meta"]}
	uploadID := state.Text(state.First(ids...))
	scope := "sfs:" + ns
	commit := sub != "/file" && (match != nil || state.First(ids...) != nil || len(state.Array(kss["commit_metas"])) > 0)
	var rec obj
	var blob Blob
	if h.Blobs == nil {
		return state.Error(503, "BLOB_UNAVAILABLE"), false
	}
	files := state.Map(doc["files"])
	collision := state.Error(409, "SFS_ID_CONFLICT")
	reserved := make(map[string]bool, len(space.pending))
	for u, d := range space.pending {
		if d.known != nil && !d.known() {
			delete(space.pending, u)
			continue
		}
		reserved[state.Text(d.record["id"])] = true
	}
	if commit {
		notReady := state.Error(409, "UPLOAD_NOT_READY")
		draft := space.pending[uploadID].record
		if draft == nil || match != nil && draft["id"] != match[1] {
			return notReady, false
		}
		for _, id := range ids {
			if id != nil && id != "" && id != uploadID {
				return notReady, false
			}
		}
		// A failed save may already be durable. Only the same pending
		// operation can acknowledge it, without another blob commit or tag.
		id := state.Text(draft["id"])
		if state.Has(files, id) {
			prior := state.Map(files[id])
			if prior["_commitId"] != uploadID || prior["id"] != id || prior["status"] != "normal" {
				return collision, false
			}
			delete(space.pending, uploadID)
			return state.OK(commitData(prior)), false
		}
		b, e := h.Blobs.CommitUpload(ctx, uploadID, kss, scope)
		if e != nil || b.FileID == "" {
			return notReady, false
		}
		blob, rec = b, maps.Clone(draft)
		rec["_commitId"] = uploadID
		rec["dateModified"] = time.Now().UnixMilli()
	} else {
		now := time.Now().UnixMilli()
		name := state.Text(state.First(outer["fileName"], outer["name"], "rec_"+state.Text(now)+".m4a"))
		sha := strings.ToLower(state.Text(state.First(outer["sha1"], p["sha1"])))
		size := state.Int(state.First(outer["size"], p["size"]))
		next := state.Int(doc["idCounter"]) + 1
		taken := func(id string) bool { return state.Has(files, id) || reserved[id] }
		if state.First(outer["id"]) == nil {
			for next <= state.MaxSafe && taken(state.Text(next)) {
				next++
			}
		}
		if next > state.MaxSafe {
			return state.Corrupt(), false
		}
		id := state.ID(state.First(outer["id"], next))
		if id == "" {
			return state.Invalid(), false
		}
		if taken(id) {
			return collision, false
		}
		var d draft
		uploadCtx := ledger.WithUploadObserver(ctx, func(known func() bool) { d.known = known })
		sess, e := h.Blobs.CreateUploadSession(uploadCtx, Upload{Scope: scope, SHA1: sha, Size: size, PackageName: "sfs." + ns, FilePath: name})
		if e != nil {
			return state.Error(422, "INVALID_UPLOAD"), false
		}
		space.reserved, doc["idCounter"] = next, next
		rec = state.Merge(outer, obj{"id": id, "fileName": name, "name": name, "sha1": sha, "size": size, "status": "normal", "dateModified": now})
		delete(rec, "_commitId") // never let request metadata supply a receipt
		if !sess.Deduplicated {
			u := sess.UploadID
			if u == "" || space.pending[u].record != nil {
				return state.Error(502, "INVALID_UPLOAD"), false
			}
			d.record = rec
			space.pending[u] = d
			url := origin + "/kss/upload/" + u
			k := obj{"upload_id": u, "uploadId": u, "file_meta": u, "node_urls": []string{url}, "uploadUrl": url, "block_metas": []obj{{"is_existed": 0, "block_meta": u}}, "block_infos": []obj{{"is_complete": false}}}
			return state.OK(obj{"fileExists": false, "fileId": id, "upload_id": u, "uploadId": u, "kss": k, "storage": obj{"upload_id": u, "uploadId": u, "kss": k}}), false
		}
		blob = sess.Blob
	}
	if blob.FileID == "" {
		return state.Error(409, "UPLOAD_NOT_READY"), false
	}
	tag := state.Int(doc["tagCounter"]) + 1
	if tag > state.MaxSafe {
		return state.Corrupt(), false
	}
	doc["tagCounter"] = tag
	rec["tag"], rec["_blobFileId"], rec["sha1"], rec["size"] = tag, blob.FileID, blob.SHA1, blob.Size
	state.Map(doc["files"])[state.Text(rec["id"])] = rec
	data := commitData(rec)
	if !commit {
		data["fileExists"], data["existed"] = true, true
	}
	// Retain a pending receipt on a failed save for an idempotent retry.
	if e := h.Store.PutJSONAtomic(ctx, "sfs/"+ns+"/state.json", doc); e != nil {
		return state.Failed(e), false
	}
	if commit {
		delete(space.pending, uploadID)
	}
	return state.OK(data), false
}

func commitData(rec obj) obj {
	info := format(rec)
	return obj{"fileId": rec["id"], "info": info, "content": info}
}
