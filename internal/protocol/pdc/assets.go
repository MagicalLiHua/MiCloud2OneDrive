package pdc

import (
	"context"
	"errors"
	"strconv"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func blobErr(err error) Response {
	var b *ledger.BlobError
	if errors.As(err, &b) {
		return fail(b.Code, b.Reason)
	}
	return fail(502, "STORAGE_UNAVAILABLE")
}

func asset(id string, size int64, exists bool) obj {
	return obj{"existed": exists, "assetInfo": obj{"assetId": id, "size": size, "existed": exists}}
}

func (h *Handler) assets(ctx context.Context, method, action, sub, scope string, p obj, origin string) (Response, bool) {
	if h.Blobs == nil {
		r := fail(503, "Blob engine not attached to PDC engine")
		r.Body["reason"] = "LOCAL_PDC_ASSETS_NOT_YET_ENABLED"
		r.Body["retriable"] = false
		return r, true
	}
	if method == "GET" && action != "" {
		f, e := h.Blobs.GetFile(ctx, action)
		if e != nil {
			return blobErr(e), true
		}
		if f == nil {
			return fail(404, "asset not found"), true
		}
		url := origin + "/kss/download/" + f.FileID
		if sub == "playurl" {
			return state.OK(obj{"playUrl": url, "url": url, "assetId": f.FileID, "size": f.Size, "sha1": f.SHA1}), true
		}
		a := asset(f.FileID, f.Size, true)
		a["storage"] = obj{"kss": obj{"stat": "OK", "downloadUrl": url, "storage": "local_kss_v1"}}
		return state.OK(a), true
	}
	if method != "POST" {
		return Response{}, false
	}
	if sub != "" {
		return state.Error(404, "unknown asset route"), true
	}
	storage, kss := obj{}, obj{}
	if v, ok := p["fullJson"]; ok {
		storage = state.Object(state.Object(v)["storage"])
	}
	if v, ok := storage["kss"]; ok {
		kss = state.Object(v)
	}
	if storage == nil || kss == nil {
		return state.Error(400, "invalid asset metadata"), true
	}
	for _, m := range []obj{p, storage, kss} {
		if v := m["encryptInfo"]; v != nil && v != "" && v != false {
			return state.Error(422, "unsupported encrypted asset"), true
		}
	}
	switch action {
	case "upload":
		sha := text(storage["sha1"], p["sha1"])
		size, e := strconv.ParseInt(text(storage["size"], p["size"], "0"), 10, 64)
		if e != nil {
			return fail(422, "INVALID_SIZE"), true
		}
		s, e := h.Blobs.CreateUploadSession(ctx, ledger.UploadRequest{
			BlobInfo: ledger.BlobInfo{SHA1: sha,
				Size: size},
			Binding: ledger.Binding{PkgName: scope,
				Scope:    scope,
				FilePath: text(p["type"], "asset") + "/" + text(storage["filename"], sha, "asset")},
		})
		if e != nil {
			return blobErr(e), true
		}
		if s.Deduplicated {
			return state.OK(asset(s.FileID, s.Size, true)), true
		}
		id := s.UploadID
		kss = obj{
			"stat":      "OK",
			"uploadUrl": origin + "/kss/upload/" + id,
			"file_meta": id,
			"block_metas": []obj{{"is_existed": 0,
				"block_meta": id}},
			"block_infos":  []obj{{"is_complete": false}},
			"commit_metas": []any{},
			"storage":      "local_kss_v1",
		}
		return state.OK(obj{"existed": false, "storage": obj{"upload_id": id, "uploadId": id, "kss": kss}}), true
	case "commit":
		id := ""
		for _, v := range []any{storage["uploadId"], storage["upload_id"], p["uploadId"], p["upload_id"], kss["file_meta"], kss["uploadId"], kss["upload_id"]} {
			if v == nil || v == "" {
				continue
			}
			s, ok := v.(string)
			if !ok || id != "" && id != s {
				return state.Error(409, "UPLOAD_NOT_READY"), true
			}
			id = s
		}
		if id == "" {
			return state.Error(409, "UPLOAD_NOT_READY"), true
		}
		kss = state.Merge(kss)
		if v, ok := p["commitMeta"]; ok {
			if state.Has(kss, "commit_meta") || state.Has(kss, "commit_metas") {
				return state.Error(409, "ambiguous asset commit"), true
			}
			kss["commit_meta"] = v
		}
		f, e := h.Blobs.CommitUpload(ctx, id, state.Merge(storage, obj{"commit_meta": kss}), scope)
		if e != nil {
			return blobErr(e), true
		}
		return state.OK(asset(f.FileID, f.Size, false)), true
	}
	return Response{}, false
}
