package status

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Response = state.Response
type object = map[string]any
type Breakdown struct{ GalleryBytes, RecorderBytes, BackupBytes int64 }

type GalleryCounts struct{ MediaCount, VideoCount int64 }

type RecordCounts struct {
	Gallery        *GalleryCounts
	Recorder, Note *int64
}

type QuotaHandler struct {
	Store        provider.StorageProvider
	Breakdown    func() *Breakdown
	RecordCounts func() *RecordCounts
}

// A failed optional sample must not prevent a native quota refresh.
func optional[T any](source func() *T) (value *T) {
	if source == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			value = nil
		}
	}()
	return source()
}

func (h *QuotaHandler) records(types any) object {
	counts := optional(h.RecordCounts)
	filter := state.Array(state.Decode(types))
	allow := func(kind string) bool { return filter == nil || slices.Contains(filter, any(kind)) }
	list := []object{}
	decimal := func(v int64) string { return state.Text(max(0, v)) }
	if counts != nil {
		if g := counts.Gallery; g != nil && allow("gallery") {
			list = append(list, object{"type": "gallery", "mediaCount": decimal(g.MediaCount), "videoCount": decimal(g.VideoCount)})
		}
		for _, k := range []string{"recorder", "note"} {
			n := counts.Recorder
			if k == "note" {
				n = counts.Note
			}
			if n != nil && allow(k) {
				list = append(list, object{"type": k, "count": decimal(*n)})
			}
		}
	}
	return object{"countList": list, "records": []any{}, "list": []any{}, "total": 0}
}

const vipName = "OneDrive 云空间"
const level = "ONEDRIVE"

// WebDAV may report usage without capacity. With no configured limit that
// is not evidence of exhaustion. Other providers retain their existing semantics.
func QuotaKnown(q provider.QuotaInfo) bool {
	return q.Backend != "webdav" || q.Total > 0 || q.Remaining > 0
}
func (h *QuotaHandler) overview(q provider.QuotaInfo) object {
	total, used, free := max(0, q.Total), max(0, q.Used), max(0, q.Remaining)
	warn, status := "", "normal"
	if QuotaKnown(q) && free == 0 {
		warn = "full"
	} else if total > 0 && float64(free)/float64(total) < 0.05 {
		warn = "low_percent"
	}
	if warn != "" {
		status = warn
	}
	items := object{}
	list := []object{}
	left := used
	add := func(key, name, label string, n int64) {
		n = max(0, min(left, n))
		if n == 0 {
			return
		}
		left -= n
		list = append(list, object{"Name": name, "LocalizedName": label, "Used": n})
		items[key] = object{"used": n}
	}
	if b := optional(h.Breakdown); b != nil {
		add("gallery", "GalleryImage", "相册", b.GalleryBytes)
		add("recorder", "Recorder", "录音机", b.RecorderBytes)
		add("appbackup", "AppList", "云备份", b.BackupBytes)
		add("drive", "Drive", "其他 OneDrive 文件", left)
	}
	return object{
		"Total": total, "Used": used, "Available": free, "Warn": warn, "YearlyPackageType": level, "YearlyPackageSize": total, "YearlyPackageCreateTime": 0, "YearlyPackageExpireTime": 0,
		"ItemInfoList": list, "Level": level, "VIPAvailable": true, "level": level, "vipName": vipName, "status": "normal", "backend": q.Backend,
		"quota": object{"quotaKnown": QuotaKnown(q), "total": total, "used": used, "remaining": free, "warn": warn, "quotaStatus": status, "yearlyPackageType": level, "yearlyPackageSize": total, "yearlyPackageCreateTime": 0, "yearlyPackageExpireTime": 0, "items": items},
	}
}

func timed(data object, ts int64) Response {
	r := state.OK(data)
	r.Body["ts"] = ts
	return r
}

func (h *QuotaHandler) Handle(ctx context.Context, method, pathname string, params object, origin string) (Response, bool) {
	sub, ok := strings.CutPrefix(pathname, "/mic/status/v2")
	if !ok {
		return Response{}, false
	}
	var data object
	switch sub {
	case "/user/scene/config", "/user/homepage/scene/config":
		data = object{"config": []any{}, "configs": []any{}}
	case "/user/records/detail":
		data = h.records(params["types"])
	case "/user/advoperation/pull/operationlist":
		data = object{"advOperationResultList": []any{}}
	case "/user/videoplay/level":
		if method != "GET" {
			return Response{}, false
		}
		data = object{"level": "SPECIAL_ACTIVE"}
	case "/user/cloud/control/config", "/user/banners", "/user/gallery/transfer/check":
		data = object{"banners": []any{}, "config": object{}, "needTransfer": false}
	case "/user/level":
		data = object{"vipName": vipName, "level": level, "expireTime": 0, "autoRenew": false}
	case "", "/user/quota", "/user/overview", "/user/family/quota/used", "/user/privilege/info":
		if h.Store == nil {
			return state.Error(503, "STORAGE_UNAVAILABLE"), true
		}
		q, e := h.Store.Quota(ctx)
		if e != nil {
			return state.Failed(e), true
		}
		switch sub {
		case "/user/family/quota/used":
			data = object{"usedDetails": []any{}, "role": "", "status": "none", "total": q.Total, "used": q.Used, "available": q.Remaining}
		case "/user/privilege/info":
			data = object{"vip": false, "vipName": vipName, "level": level, "trashRetentionDays": 30, "trashBinKeepTime": 30, "size": q.Total, "used": q.Used, "available": q.Remaining}
		default:
			data = h.overview(q)
		}
	default:
		return Response{}, false
	}
	switch sub {
	case "", "/user/overview", "/user/quota", "/user/level":
		ts := time.Now().UnixMilli()
		data["ts"] = ts
		return timed(data, ts), true
	}
	return state.OK(data), true
}
