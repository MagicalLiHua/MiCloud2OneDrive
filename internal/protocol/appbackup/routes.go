package appbackup

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

var route = regexp.MustCompile(`^/mic/appbackup/v[12]/user(/.*)$`)

func (h *Handler) Handle(ctx context.Context, method, path string, p obj, origin string) (Response, bool) {
	m := route.FindStringSubmatch(path)
	if m == nil {
		return Response{}, false
	}
	t, data, e := h.run(ctx, m[1], p, origin)
	if e != nil {
		return fail(e), true
	}
	// Publication is irreversible here. The handoff must not run inside the
	// catalog lock or turn an already committed backup into a failed request.
	if t.pruned != nil {
		pending := []string{}
		for _, id := range t.pruned.Pruned {
			if removed, e := h.RemoveUnretainedManifest(ctx, id); e != nil || !removed {
				pending = append(pending, id)
			}
		}
		data["cleanupPending"] = pending
		if h.CleanupQueue != nil {
			if _, e := h.CleanupQueue.Enqueue(ctx, CleanupBatch{pending, t.pruned.Candidates}); e == nil {
				_ = h.ack(ctx, t.batchID, *t.pruned)
			}
		}
	}
	return ok(data), true
}

func (h *Handler) run(ctx context.Context, sub string, p obj, origin string) (*tx, obj, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	t, e := h.load(ctx)
	if e != nil {
		return nil, nil, e
	}
	data, e := t.handle(sub, p, origin)
	if e == nil && t.dirty {
		e = t.save()
	}
	if e != nil && t.cancel != "" {
		h.Blobs.CancelUpload(t.cancel)
	}
	return t, data, e
}

func bounds(p obj, n, def, cap int) (int, int) {
	start := min(n, max(0, int(state.Int(p["offset"]))))
	size := min(cap, max(1, int(state.Int(state.First(p["limit"], def)))))
	return start, min(n, start+size)
}

func (t *tx) handle(sub string, p obj, origin string) (obj, error) {
	id := text(p["udid"], p["targetUdid"], "default-device")
	target := text(p["targetUdid"], id)
	if !key(id) || !key(target) {
		return nil, errInvalid
	}
	for _, k := range []string{"udid", "targetUdid", "pkgName"} {
		if v := p[k]; v != nil {
			if _, ok := v.(string); !ok {
				return nil, errInvalid
			}
		}
	}
	if n := text(p["pkgName"]); n != "" && !pkgKey(n) {
		return nil, errInvalid
	}
	explicit := text(p["targetUdid"], p["udid"]) != ""
	if selected(p) && !explicit {
		switch sub {
		case "/restore", "/app/summary", "/apk/data/file/list", "/request_download", "/pkg/batch_delete", "/summary":
			target = ""
			for k, d := range t.Devices {
				refs, e := d.catalog(p)
				if e != nil {
					return nil, e
				}
				if len(refs) == 0 {
					continue
				}
				if target != "" {
					return nil, problem{409, "AMBIGUOUS_BACKUP_ID"}
				}
				target = k
			}
			if target == "" {
				return nil, errMissing
			}
		}
	}
	if t.Blobs == nil && (sub == "/request_upload" || sub == "/upload_commit" || sub == "/apk/data/file/exists") {
		return nil, problem{503, "BLOB_ENGINE_UNAVAILABLE"}
	}
	switch sub {
	case "/cloud/control/list":
		return obj{
			"appDataBackupVisible": true,
			"config": obj{"enableApkDataBackup": true,
				"enableAutoBackup": true,
				"backend":          "onedrive-local"},
		}, nil
	case "/device_info":
		return obj{"productIconUrl": t.ensure(id).Icon}, nil
	case "/quota":
		q, e := t.Store.Quota(t.ctx)
		if e != nil {
			return nil, e
		}
		return obj{"total": q.Total, "usedTotal": q.Used, "used": q.Used, "remaining": q.Remaining}, nil
	case "/all_backups":
		return t.list(p)
	case "/start":
		return t.start(id, p)
	case "/request_upload":
		return t.request(id, p, origin)
	case "/upload_commit":
		return t.commit(id, p)
	case "/apk/data/file/exists":
		return t.exists(id, p)
	case "/pkg/task/operate":
		return t.packageTasks(id, p)
	case "/total/task/operate":
		w := t.Working[id]
		if e := w.check(p); e != nil {
			return nil, e
		}
		return t.publish(t.ensure(id), w)
	case "/total/task/query", "/pkg/task/query":
		return t.query(p, sub == "/pkg/task/query")
	case "/request_download":
		ids := []string{target}
		if !explicit && !selected(p) {
			ids = names(t.Devices)
		}
		for _, id := range ids {
			v, e := t.view(id, p)
			if e != nil {
				return nil, e
			}
			for _, f := range v.Packages.all() {
				if f.FileID != p["fileId"] {
					continue
				}
				if e = t.verify([]file{f}, true); e != nil {
					return nil, e
				}
				return obj{
					"fileId": f.FileID,
					"sha1":   f.SHA1,
					"md5":    f.MD5,
					"size":   f.Size,
					"kss": obj{"stat": "OK",
						"downloadUrl": origin + "/kss/download/" + f.FileID,
						"storage":     "local_kss_v1"},
				}, nil
			}
		}
		return nil, problem{404, "fileId not found"}
	case "/switch_state/update":
		d := t.ensure(target)
		d.Switch = state.Int(state.First(p["switchState"], 1))
		t.dirty = true
		return obj{"switchState": d.Switch}, nil
	case "/clear":
		delete(t.Working, target)
		delete(t.Devices, target)
		t.dirty = true
		return obj{"cleared": true}, nil
	case "/summary", "/restore", "/app/summary", "/apk/data/file/list", "/pkg/batch_delete":
		v, e := t.view(target, p)
		if e != nil {
			return nil, e
		}
		return t.readRoute(sub, p, v, t.Devices[target])
	default:
		return nil, problem{404, "unknown backup route"}
	}
}

func (t *tx) list(p obj) (obj, error) {
	rows := []obj{}
	target := text(p["targetUdid"])
	if target == "" && selected(p) {
		target = text(p["udid"])
	}
	for _, id := range names(t.Devices) {
		if target != "" && target != id {
			continue
		}
		d := t.Devices[id]
		refs, e := d.catalog(p)
		if e != nil {
			return nil, e
		}
		for _, r := range refs {
			v, e := t.read(d, r)
			if e != nil {
				return nil, e
			}
			if len(v.Packages) == 0 {
				continue
			}
			rows = append(rows, obj{
				"udid":            id,
				"product":         v.Product,
				"backupTime":      v.Time,
				"size":            v.Packages.size(),
				"protocolVersion": v.Protocol,
				"encryptVersion":  v.Encryption,
				"switchState":     d.Switch,
				"productIconUrl":  v.Icon,
				"backupId":        v.ID,
				"snapshotId":      r.Snapshot,
			})
		}
	}
	if selected(p) && len(rows) == 0 {
		return nil, errMissing
	}
	sort.SliceStable(rows, func(i, j int) bool {
		for _, k := range []string{"backupTime", "backupId"} {
			a, b := state.Int(rows[i][k]), state.Int(rows[j][k])
			if a != b {
				return a > b
			}
		}
		return false
	})
	i, j := bounds(p, len(rows), 20, 100)
	return obj{"backupList": rows[i:j], "nextOffset": j, "lastPage": j == len(rows)}, nil
}

func (t *tx) readRoute(sub string, p obj, v view, d *device) (obj, error) {
	switch sub {
	case "/summary":
		q, err := t.Store.Quota(t.ctx)
		if err != nil {
			return nil, err
		}
		refs, e := d.catalog(nil)
		if e != nil {
			return nil, e
		}
		n := 0
		for _, r := range refs {
			if len(r.Removed) != r.PackageCount {
				n++
			}
		}
		return obj{
			"modifyTime":  d.ModifyTime,
			"quota":       q.Total,
			"used":        q.Used,
			"backupNum":   n,
			"switchState": d.Switch,
			"size":        v.Packages.size(),
		}, nil
	case "/pkg/batch_delete":
		raw := p["packageList"]
		if raw == nil {
			raw = []any{}
		}
		list := state.Array(state.Decode(raw))
		if list == nil {
			return nil, errInvalid
		}
		seen := map[string]bool{}
		var remove []string
		for _, x := range list {
			name, _ := x.(string)
			if !pkgKey(name) {
				return nil, errInvalid
			}
			if !seen[name] && v.Packages[name] != nil {
				remove = append(remove, name)
				seen[name] = true
			}
		}
		if len(remove) > 0 {
			if v.ref != nil {
				if e := t.indexLegacy(d, []*ref{v.ref}); e != nil {
					return nil, e
				}
				v.ref.Removed = append(v.ref.Removed, remove...)
				if d.Active == 0 {
					d.Active = v.ID
				}
			}
			for _, name := range remove {
				delete(v.Packages, name)
			}
			if d.Active == v.ID {
				d.Size = v.Packages.size()
			}
			d.ModifyTime = time.Now().UnixMilli()
			t.dirty = true
		}
		return obj{"deleted": len(remove)}, nil
	case "/apk/data/file/list":
		var files []file
		if pkg := v.Packages[text(p["pkgName"])]; pkg != nil {
			files = pkg.Files
		}
		i, j := bounds(p, len(files), 100, 500)
		page := files[i:j]
		if v.ref != nil {
			if e := t.verify(page, true); e != nil {
				return nil, e
			}
		}
		rows := []obj{}
		for _, f := range page {
			rows = append(rows, obj{
				"fileType": state.First(f.FileType, "apkDataFile"),
				"fileId":   f.FileID,
				"filePath": f.FilePath,
				"size":     f.Size,
				"md5":      f.MD5,
				"sha1":     f.SHA1,
			})
		}
		return obj{"files": rows, "hasMore": j < len(files)}, nil
	case "/app/summary":
		apks, data := []obj{}, []obj{}
		for _, name := range names(v.Packages) {
			pkg := v.Packages[name]
			if len(pkg.files()) == 0 {
				continue
			}
			if pkg.APK != nil {
				apks = append(apks, obj{"pkgName": name, "label": pkg.Label, "size": pkg.APK.Size})
			}
			data = append(data, obj{"pkgName": name, "label": pkg.Label, "size": pkg.dataSize()})
		}
		return obj{"apkSummarys": apks, "apkDataSummarys": data}, nil
	}
	if v.ref != nil && len(v.Packages) == 0 {
		return nil, errDeleted
	}
	// read already validated the entire manifest against the file index.
	// Exclude empty working packages before computing the restore cursor.
	list := names(v.Packages)
	visible := list[:0]
	for _, name := range list {
		if pkg := v.Packages[name]; pkg != nil && (pkg.APK != nil || len(pkg.Files) > 0) {
			visible = append(visible, name)
		}
	}
	i, j := bounds(p, len(visible), 50, 200)
	page := visible[i:j]
	if v.ref != nil {
		var files []file
		for _, name := range page {
			files = append(files, v.Packages[name].files()...)
		}
		if e := t.verify(files, true); e != nil {
			return nil, e
		}
	}
	rows := make([]obj, 0, len(page))
	for _, name := range page {
		pkg := v.Packages[name]
		apk := pkg.APK
		if apk == nil {
			apk = &file{}
		}
		id := v.ID
		if id == 0 {
			id = max(1, pkg.WorkingID)
		}
		row := obj{
			"backupId":    id,
			"pkgName":     name,
			"label":       text(pkg.Label, name),
			"versionName": text(pkg.VersionName, "1.0"),
			"versionCode": max(1, pkg.VersionCode),
			"pkgMd5":      text(pkg.MD5, apk.MD5),
			"inMarket":    false,
			"isActiveIco": false,
			"fileId":      apk.FileID,
			"sha1":        apk.SHA1,
			"md5":         apk.MD5,
			"size":        apk.Size,
		}
		if v.ref != nil {
			row["snapshotId"] = v.ref.Snapshot
		}
		rows = append(rows, row)
	}
	return obj{"appList": rows, "nextOffset": j, "lastPage": j == len(visible), "isNewDevice": false}, nil
}

func (t *tx) packageTasks(id string, p obj) (obj, error) {
	w := t.Working[id]
	if e := w.check(p); e != nil {
		return nil, e
	}
	var rows []obj
	if raw := p["packageInfoList"]; raw != nil && raw != "" {
		rows = state.Batch(raw)
		if rows == nil {
			return nil, errInvalid
		}
	}
	if len(rows) == 0 {
		rows = []obj{{"name": text(p["name"], p["pkgName"])}}
	}
	now := time.Now().UnixMilli()
	list := []obj{}
	t.Last = nil
	for _, r := range rows {
		name := text(r["pkgName"], r["name"])
		if w == nil || !w.ready(name) {
			return nil, problem{409, "PACKAGE_NOT_READY"}
		}
		n := t.task(name, w.Packages[name].dataSize(), now)
		t.Last = append(t.Last, n)
		list = append(list, obj{"taskId": n, "name": name, "pkgName": name})
	}
	return obj{"taskList": list, "expireTime": now + 3600000, "interval": 100}, nil
}

func (t *tx) query(p obj, pkg bool) (obj, error) {
	ids := []any{p["taskId"]}
	if pkg {
		raw := p["taskIdList"]
		switch {
		case raw == nil || raw == "":
			ids = state.Array(t.Last)
		case state.Array(raw) != nil:
			ids = state.Array(raw)
		case strings.HasPrefix(strings.TrimSpace(text(raw)), "["):
			ids = state.Array(state.Decode(raw))
			if ids == nil {
				return nil, errInvalid
			}
		default:
			ids = nil
			for _, v := range strings.Split(text(raw), ",") {
				if s := strings.TrimSpace(v); s != "" {
					ids = append(ids, s)
				}
			}
		}
	}
	missing := problem{404, "TASK_NOT_FOUND"}
	if len(ids) == 0 {
		return nil, missing
	}
	list := []obj{}
	for _, id := range ids {
		a := t.Tasks[text(id)]
		if a == nil || state.Has(a, "pkgName") != pkg {
			return nil, missing
		}
		row := obj{"operateStatus": a["status"], "errCode": a["errCode"], "backupSize": a["backupSize"], "backupLastModifyTime": a["ts"]}
		if !pkg {
			row["ts"] = a["ts"]
			return row, nil
		}
		row["taskId"] = a["taskId"]
		row["dataFileSize"] = a["backupSize"]
		list = append(list, row)
	}
	return obj{"ts": time.Now().UnixMilli(), "list": list}, nil
}
