package appbackup

import (
	"strconv"
	"strings"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func count(p obj) (*int64, error) {
	v := p["expectedFileCount"]
	if v == nil {
		v = p["fileCount"]
	}
	if v == nil {
		return nil, nil
	}
	n, e := strconv.ParseUint(text(v), 10, 53)
	if e != nil {
		return nil, errInvalid
	}
	i := int64(n)
	return &i, nil
}

func (w *work) check(p obj) error {
	for _, k := range []string{"workingId", "backupId"} {
		if v, ok := p[k]; ok && (w == nil || text(v) != text(w.ID)) {
			return errWork
		}
	}
	return nil
}

func (t *tx) working(id string, p obj, start bool) (*work, error) {
	w := t.Working[id]
	if w == nil || start {
		next := int64(1)
		if d := t.Devices[id]; d != nil {
			refs, e := d.catalog(nil)
			if e != nil {
				return nil, e
			}
			next = max(next, d.Next, d.Active+1)
			if len(refs) > 0 {
				next = max(next, refs[0].ID+1)
			}
		}
		if w != nil {
			next = max(next, w.ID+1)
		}
		if !validID(next) || !validID(next+1) {
			return nil, errSnapshot
		}
		w = &work{ID: next, Implicit: !start, Packages: packages{}, Pending: map[string]pending{}, Expected: []obj{}}
		t.Working[id] = w
	}
	if start {
		return w, nil
	}
	return w, w.check(p)
}

func (t *tx) start(id string, p obj) (obj, error) {
	d := t.ensure(id)
	w, e := t.working(id, p, true)
	if e != nil {
		return nil, e
	}
	d.Next = w.ID + 1
	d.Staging = w.ID
	w.Product = text(p["product"])
	w.DeviceID = text(p["deviceId"])
	if w.Count, e = count(p); e != nil {
		return nil, e
	}
	if v := p["appList"]; v != nil && v != "" {
		a := state.Batch(v)
		if a == nil {
			return nil, errInvalid
		}
		for _, row := range a {
			name, _ := row["pkgName"].(string)
			if !pkgKey(name) || w.Packages[name] != nil {
				return nil, errInvalid
			}
			n, e := count(row)
			if e != nil {
				return nil, e
			}
			pkg := &packageInfo{
				Name:        name,
				Label:       text(row["label"], name),
				Files:       []file{},
				VersionName: text(row["versionName"], "1.0"),
				VersionCode: state.Int(state.First(row["versionCode"], 1)), MD5: text(row["pkgMd5"]),
				WorkingID: w.ID,
				Count:     n,
			}
			w.Packages[name] = pkg
			if v, ok := row["files"]; ok {
				files := state.Batch(v)
				if files == nil {
					return nil, errInvalid
				}
				for _, f := range files {
					w.Expected = append(w.Expected, state.Merge(f, obj{"pkgName": name}))
				}
			}
			if v, ok := row["apk"]; ok {
				f := state.Object(v)
				if f == nil {
					return nil, errInvalid
				}
				w.Expected = append(w.Expected, state.Merge(f, obj{"pkgName": name, "fileType": "apk"}))
			}
		}
	}
	q, err := t.Store.Quota(t.ctx)
	if err != nil {
		return nil, err
	}
	t.dirty = true
	return obj{
		"workingId":           w.ID,
		"enableApkDataBackup": true,
		"appList":             []any{},
		"total":               q.Total,
		"usedTotal":           q.Used,
		"diffSize":            0,
	}, nil
}

func apk(kind any, path string) bool {
	return kind == "apk" || text(kind) == "" && strings.HasSuffix(path, ".apk")
}

// Older catalogs pinned the target but not the expected digest.
func (v pending) matchesRetry(path string, retry *ledger.BlobInfo) bool {
	if retry == nil || v.Path != path {
		return false
	}
	want := v.Expected
	return want == nil || want.Size == retry.Size &&
		strings.EqualFold(want.SHA1, retry.SHA1) && strings.EqualFold(want.MD5, retry.MD5)
}

func (t *tx) checkPending(w *work, name, path string, kind any, except string, retry *ledger.BlobInfo) error {
	if name == "" || path == "" && !apk(kind, path) {
		return nil
	}
	for id, v := range w.Pending {
		if id == except || v.Name != name {
			continue
		}
		if apk(kind, path) == apk(v.Type, v.Path) && (apk(kind, path) || path == v.Path) {
			// Only a new request for the same target can replace a lost ticket.
			if v.matchesRetry(path, retry) && !t.Blobs.HasUpload(id) {
				delete(w.Pending, id)
				continue
			}
			return problem{409, "UPLOAD_ALREADY_PENDING"}
		}
	}
	return nil
}

func (p *packageInfo) find(kind any, path string) *file {
	if p == nil {
		return nil
	}
	if apk(kind, path) {
		return p.APK
	}
	for _, f := range p.Files {
		if f.FilePath == path {
			return &f
		}
	}
	return nil
}

func (w *work) ready(name string) bool {
	pkg := w.Packages[name]
	n := len(pkg.files())
	if n == 0 || pkg.Count != nil && *pkg.Count != int64(n) {
		return false
	}
	for _, p := range w.Pending {
		if p.Name == name {
			return false
		}
	}
	for _, v := range w.Expected {
		if v["pkgName"] != name {
			continue
		}
		f := pkg.find(v["fileType"], text(v["filePath"]))
		if f == nil {
			return false
		}
		if sha := text(v["sha1"]); sha != "" && !strings.EqualFold(f.SHA1, sha) {
			return false
		}
		if md := text(v["md5"]); md != "" && !strings.EqualFold(f.MD5, md) {
			return false
		}
		if s := text(v["size"]); s != "" && s != text(f.Size) {
			return false
		}
	}
	return true
}

func (t *tx) attach(w *work, id, name, path string, kind any, meta obj, b ledger.BlobFile, except string) error {
	if !pkgKey(name) || !apk(kind, path) && path == "" {
		return errInvalid
	}
	if e := t.checkPending(w, name, path, kind, except, nil); e != nil {
		return e
	}
	t.ensure(id)
	p := w.Packages[name]
	if p == nil {
		p = &packageInfo{Name: name, Label: name, Files: []file{}}
		w.Packages[name] = p
	}
	f := file{FileID: b.FileID, BlobInfo: b.BlobInfo}
	if apk(kind, path) {
		p.APK = &f
	} else {
		if text(kind) == "" {
			kind = "apkDataFile"
		}
		ns, _ := strconv.ParseInt(text(meta["clientModifyTimeNs"]), 10, 64)
		f.FileType = kind
		f.FilePath = path
		f.Modified = &ns
		files := []file{}
		for _, old := range p.Files {
			if old.FilePath != path {
				files = append(files, old)
			}
		}
		p.Files = append(files, f)
	}
	t.dirty = true
	return nil
}

func metadata(v any) obj {
	if v == nil || v == "" {
		return obj{}
	}
	return state.Object(v)
}

func info(p, f obj) (ledger.BlobInfo, error) {
	n, e := strconv.ParseInt(text(p["size"], f["size"], "0"), 10, 64)
	if e != nil || n < 0 {
		return ledger.BlobInfo{}, errInvalid
	}
	return ledger.BlobInfo{Size: n, SHA1: text(p["sha1"], f["sha1"]), MD5: text(p["md5"], f["md5"])}, nil
}

func (t *tx) request(id string, p obj, origin string) (obj, error) {
	a, f := metadata(p["appMeta"]), metadata(p["fileMeta"])
	if a == nil || f == nil {
		return nil, errInvalid
	}
	name := text(f["pkgName"], a["pkgName"], p["pkgName"])
	if name != "" && !pkgKey(name) {
		return nil, errInvalid
	}
	path := text(f["filePath"], a["filePath"])
	kind := state.First(f["fileType"], a["fileType"])
	if kind == nil {
		kind = ""
	}
	if v := state.First(f["filePath"], a["filePath"]); v != nil && v != path {
		return nil, errInvalid
	}
	if kind != "" && text(kind) == "" {
		return nil, errInvalid
	}
	// A required ticket must be replaceable by target after engine restart.
	// Only unbound, optional uploads may defer their target until commit.
	required := name != "" || state.Has(p, "workingId") || state.Has(p, "backupId")
	if required && (name == "" || !apk(kind, path) && strings.TrimSpace(path) == "") {
		return nil, errInvalid
	}
	w, e := t.working(id, p, false)
	if e != nil {
		return nil, e
	}
	expected, e := info(p, f)
	if e != nil {
		return nil, e
	}
	if e = t.checkPending(w, name, path, kind, "", &expected); e != nil {
		return nil, e
	}
	s, e := t.Blobs.CreateUploadSession(t.ctx, ledger.UploadRequest{
		BlobInfo: expected,
		Binding: ledger.Binding{Scope: "appbackup",
			FileType:  kind,
			FilePath:  path,
			PkgName:   name,
			UDID:      id,
			WorkingID: text(w.ID)},
	})
	if e != nil {
		return nil, e
	}
	if s.Deduplicated {
		if name != "" {
			if e = t.attach(w, id, name, path, kind, f, ledger.BlobFile{BlobInfo: s.BlobInfo, FileID: s.FileID}, ""); e != nil {
				return nil, e
			}
		}
		return obj{
			"fileId":  s.FileID,
			"existed": true,
			"kss": obj{"stat": "FILE_EXISTED",
				"fileId":       s.FileID,
				"file_meta":    s.FileID,
				"commit_metas": []any{}},
		}, nil
	}
	w.Pending[s.UploadID] = pending{Name: name, Path: path, Type: kind, Expected: &expected,
		Required: required}
	t.cancel = s.UploadID
	t.dirty = true
	return obj{
		"uploadId": s.UploadID,
		"existed":  false,
		"kss": obj{"stat": "OK",
			"uploadUrl":    origin + "/kss/upload/" + s.UploadID,
			"file_meta":    s.UploadID,
			"commit_metas": []any{},
			"storage":      "local_kss_v1"},
	}, nil
}

func (t *tx) commit(id string, p obj) (obj, error) {
	upload, _ := p["uploadId"].(string)
	if upload == "" || strings.HasPrefix(upload, "dedup_") {
		return nil, problem{409, "UPLOAD_NOT_READY"}
	}
	mismatch := problem{409, "UPLOAD_TARGET_MISMATCH"}
	wire := p["file_meta"]
	if s, ok := wire.(string); ok && strings.HasPrefix(s, "upl_") {
		if s != upload {
			return nil, mismatch
		}
		wire = nil
	}
	f := metadata(state.First(p["fileMeta"], wire))
	if f == nil {
		return nil, errInvalid
	}
	b, e := t.Blobs.CommitUpload(t.ctx, upload, state.First(p["commitMeta"], p["commit_metas"], p["commit_meta"]), "appbackup")
	if e != nil {
		return nil, e
	}
	name := text(f["pkgName"], p["pkgName"], b.PkgName)
	path := text(f["filePath"], b.FilePath)
	kind := state.First(f["fileType"], b.FileType)
	if b.PkgName != "" && b.PkgName != name ||
		b.FilePath != "" && b.FilePath != path ||
		text(b.FileType) != "" && text(kind) != text(b.FileType) ||
		id != b.UDID && text(p["udid"], p["targetUdid"]) != "" ||
		text(p["workingId"]) != "" && text(p["workingId"]) != b.WorkingID {
		return nil, mismatch
	}
	w := t.Working[b.UDID]
	stale := problem{409, "STALE_UPLOAD"}
	if w == nil || text(w.ID) != b.WorkingID {
		return nil, stale
	}
	if e = w.check(p); e != nil {
		return nil, e
	}
	if !pkgKey(name) {
		return nil, errInvalid
	}
	if _, ok := w.Pending[upload]; !ok {
		old := w.Packages[name].find(kind, path)
		if old == nil || old.FileID != b.FileID {
			return nil, stale
		}
	} else {
		if e = t.attach(w, b.UDID, name, path, kind, f, b, upload); e != nil {
			return nil, e
		}
		delete(w.Pending, upload)
	}
	return obj{"fileId": b.FileID, "sha1": b.SHA1, "md5": b.MD5, "size": b.Size}, nil
}

func (t *tx) exists(id string, p obj) (obj, error) {
	w, e := t.working(id, p, false)
	if e != nil {
		return nil, e
	}
	raw := state.Decode(p["appFiles"])
	parent := state.Map(raw)
	if parent != nil {
		raw = parent["data"]
	}
	files := state.Batch(raw)
	if files == nil {
		return nil, errInvalid
	}
	list := []obj{}
	for _, v := range files {
		name := text(v["pkgName"], parent["pkgName"])
		path := text(v["filePath"])
		if name != "" && !pkgKey(name) {
			return nil, errInvalid
		}
		x, e := info(nil, v)
		if e != nil {
			return nil, e
		}
		b, e := t.Blobs.FindVerified(t.ctx, x)
		if e != nil {
			return nil, e
		}
		if b != nil && text(v["size"]) != "" && x.Size != b.Size {
			b = nil
		}
		fid := ""
		if b != nil {
			fid = b.FileID
		}
		list = append(list, obj{"pkgName": name, "filePath": path, "md5": x.MD5, "size": x.Size, "exist": b != nil, "fileId": fid})
		if name == "" || path == "" {
			continue
		}
		if b != nil {
			if e = t.attach(w, id, name, path, "apkDataFile", v, *b, ""); e != nil {
				return nil, e
			}
		} else if p["workingId"] != nil || p["backupId"] != nil {
			w.Expected = append(w.Expected, state.Merge(v, obj{"pkgName": name, "fileType": "apkDataFile"}))
			t.dirty = true
		}
	}
	return obj{"list": list}, nil
}
