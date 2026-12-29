package gallery

import (
	"context"
	"maps"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/huali/m2od/internal/ledger"
)

const maxThumbnailBytes = 2 << 20

var fileIDPattern = regexp.MustCompile(`^fid_[a-f0-9]{24}$`)

// BlobReader is optional for standalone preview callers. Original KSS
// downloads always require an authoritative index entry.
type BlobReader interface {
	GetFile(context.Context, string) (*ledger.BlobFile, error)
}

func validBlob(f *ledger.BlobFile, id string) bool {
	return f != nil && f.FileID == id && f.Size > 0 && validSHA1(f.SHA1) && steadyMD5.MatchString(f.MD5)
}

// Reuse one validated index per batch, never across requests. A stale
// receipt must neither suppress a new preview nor point at the original.
type thumbnailProjection struct {
	state  *State
	blobs  BlobReader
	ctx    context.Context
	loaded bool
	index  map[string]ledger.BlobFile
}

func (s *Service) thumbnailFiles(ctx context.Context) *thumbnailProjection {
	return &thumbnailProjection{state: s.state, blobs: s.opt.Blobs, ctx: ctx}
}

func (p *thumbnailProjection) file(key string) *ledger.BlobFile {
	b := p.blobs
	if bulk, ok := b.(interface {
		FileIndex(context.Context) (map[string]ledger.BlobFile, error)
	}); ok {
		if !p.loaded {
			p.loaded = true
			if files, err := bulk.FileIndex(p.ctx); err == nil {
				p.index = files
			}
		}
		file := p.index[key]
		return &file
	}
	// Non-bulk readers also get at most one lookup per file ID.
	if p.index == nil {
		p.index = make(map[string]ledger.BlobFile)
	}
	file, seen := p.index[key]
	if !seen {
		if f, err := b.GetFile(p.ctx, key); err == nil && f != nil {
			file = *f
		}
		p.index[key] = file
	}
	return &file
}

type previewProbe interface {
	PreviewExists(context.Context, ledger.BlobInfo) bool
}

// candidates performs the per-item privacy and original-file checks before
// any shared preview probe. The bulk index is only read by the caller.
func (p *thumbnailProjection) candidates(id string, accept func(string, ledger.BlobInfo) bool) Row {
	it := p.state.visibleItem(id)
	out := Row{}
	if it == nil {
		return out
	}
	for res, v := range p.state.Thumbnails[id] {
		key := thumbFile(v)
		if key == "" || !steadyResolution.MatchString(res) || key == text(it["_fileId"]) || key == text(it["_cloudpierItemId"]) {
			continue
		}
		if p.blobs != nil {
			f := p.file(key)
			if !validBlob(f, key) || f.Size > maxThumbnailBytes || strings.EqualFold(f.SHA1, text(it["sha1"])) {
				continue
			}
			if !accept(key, f.BlobInfo) {
				continue
			}
		}
		out[res] = key
	}
	return out
}

func (p *thumbnailProjection) forItem(id string) Row {
	probe, ok := p.blobs.(previewProbe)
	return p.candidates(id, func(_ string, info ledger.BlobInfo) bool {
		return !ok || probe.PreviewExists(p.ctx, info)
	})
}

// Project only the requested page. Workers own distinct results; they never
// access the Gallery state, the shared index or response maps.
func (p *thumbnailProjection) page(ids []string) map[string]Row {
	type check struct {
		info  ledger.BlobInfo
		found bool
	}
	probe, ok := p.blobs.(previewProbe)
	checks := make(map[string]*check)
	rows := make(map[string]Row, len(ids))
	for _, id := range ids {
		if p.ctx.Err() != nil {
			return nil
		}
		rows[id] = p.candidates(id, func(key string, info ledger.BlobInfo) bool {
			if ok && checks[key] == nil {
				checks[key] = &check{info: info}
			}
			return true
		})
	}
	if len(checks) == 0 {
		return rows
	}
	jobs := make(chan *check, len(checks))
	for _, c := range checks {
		jobs <- c
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(4, len(checks)) {
		wg.Go(func() {
			for c := range jobs {
				if p.ctx.Err() != nil {
					return
				}
				c.found = probe.PreviewExists(p.ctx, c.info)
			}
		})
	}
	wg.Wait()
	for _, row := range rows {
		for res, key := range row {
			if !checks[thumbFile(key)].found {
				delete(row, res)
			}
		}
	}
	return rows
}

func thumbSlot(res string) string {
	if res == "large" || number(res) >= 1024 {
		return "large"
	}
	return "small"
}

func thumbFile(v any) string {
	file, _ := v.(string)
	if !fileIDPattern.MatchString(file) {
		return ""
	}
	return file
}

// A proxy URL is not a thumbnail receipt. Advertise an upload requirement
// independently for each slot until its own file has been committed.
func thumbStatus(t Row) Row {
	ready := map[string]bool{}
	for res, v := range t {
		if steadyResolution.MatchString(res) && thumbFile(v) != "" {
			ready[thumbSlot(res)] = true
		}
	}
	out := Row{}
	for slot, side := range map[string]int{"small": 320, "large": 1280} {
		if ready[slot] {
			out[slot+"Status"] = "custom"
			continue
		}
		out[slot+"Status"] = "temp"
		out[slot+"SizeInfo"] = Row{"width": side, "height": side, "compressInt": 85}
	}
	return out
}

func (s *Service) visibleItem(id string) Row {
	return s.state.visibleItem(id)
}

func (st *State) visibleItem(id string) Row {
	it := st.Items[id]
	if !validID(id) || text(it["id"]) != id || !active(it) || privateRecord(it) {
		return nil
	}
	group := text(it["groupId"])
	album := st.Albums[group]
	if group == "1000" || album != nil && (!active(album) || privateAlbum(album)) {
		return nil
	}
	return it
}

// Never fall back to the original file (especially for videos).
func (s *State) thumbURL(id, res, origin string, t Row) string {
	it := s.visibleItem(id)
	if it == nil {
		return ""
	}
	file := func(r string) string { return thumbFile(t[r]) }
	for _, candidate := range []string{res, "large", "medium", "small"} {
		if candidate != "" {
			if key := file(candidate); key != "" {
				return origin + "/kss/download/" + url.PathEscape(key)
			}
		}
	}
	// JSON.stringify visits array-index keys in ascending numeric order.
	best := ""
	for candidate := range t {
		if steadyResolution.MatchString(candidate) && file(candidate) != "" && (best == "" || number(candidate) < number(best)) {
			best = candidate
		}
	}
	if best != "" {
		return origin + "/kss/download/" + url.PathEscape(file(best))
	}
	if validProviderID(text(it["_cloudpierItemId"])) {
		return origin + "/cloudpier-thumb/" + id
	}
	return ""
}

func (s *Service) thumbInfo(ctx context.Context, id, res, origin string) Response {
	if s.visibleItem(id) == nil {
		return missing()
	}
	if res != "" && !steadyResolution.MatchString(res) {
		return invalid()
	}
	t := s.thumbnailFiles(ctx).forItem(id)
	out := thumbStatus(t)
	content := Row{}
	if link := s.state.thumbURL(id, res, origin, t); link != "" {
		content["url"], content["downloadUrl"] = link, link
		maps.Copy(out, content)
	}
	out["content"] = content
	return ok(out)
}

func (p *thumbnailProjection) thumbnails(e envelope, origin string) Response {
	raw, _ := e.field("ids")
	if csv, ok := raw.(string); ok && !strings.HasPrefix(strings.TrimSpace(csv), "[") {
		if strings.Count(csv, ",") >= 200 {
			return invalid()
		}
		ids := strings.Split(csv, ",")
		for i := range ids {
			ids[i] = strings.TrimSpace(ids[i])
		}
		raw = ids
	}
	ids, valid := parseIDs(raw, false)
	if !valid {
		return invalid()
	}
	resolution, _ := e.field("resolution")
	res := text(resolution)
	if resolution == nil {
		width, _ := e.field("width")
		height, _ := e.field("height")
		res = "small"
		if max(number(width), number(height)) >= 1024 {
			res = "large"
		}
	}
	if !steadyResolution.MatchString(res) {
		return invalid()
	}
	keys := make([]string, len(ids))
	for i, row := range ids {
		keys[i] = text(row["id"])
	}
	rows := p.page(keys)
	if p.ctx.Err() != nil {
		return paused()
	}
	content := Row{}
	for id, t := range rows {
		if link := p.state.thumbURL(id, res, origin, t); link != "" {
			content[id] = Row{"isUrl": true, "data": link, "url": link, "downloadUrl": link}
		}
	}
	return ok(Row{"content": content})
}

// Stock SFS sends one thumbnailInfos entry with requestThumbMeta as either
// a JSON object or JSON-in-form string. Do not merge that object over fields
// supplied elsewhere; validate the original envelopes as well.
func thumbnailMeta(e envelope) Row {
	batch, _ := e.field("thumbnailInfos")
	meta := Row{}
	for _, part := range e.parts {
		if has(part, "requestThumbMeta") || (has(part, "thumbnailInfos") && batch == nil) {
			return nil
		}
		maps.Copy(meta, pick(part, "resolution", "size", "sha1", "md5"))
	}
	if batch == nil {
		return meta
	}
	entries := array(batch)
	if len(entries) != 1 || len(meta) != 0 {
		return nil
	}
	entry, ok := entries[0].(Row)
	if !ok {
		return nil
	}
	meta = object(entry["requestThumbMeta"])
	if !has(meta, "resolution") {
		return nil
	}
	return meta
}

func (s *Service) startThumb(e envelope, id, origin string) Response {
	it := s.visibleItem(id)
	if it == nil {
		return missing()
	}
	if it["status"] != "custom" {
		return paused()
	}
	m := thumbnailMeta(e)
	sha := strings.ToLower(text(m["sha1"]))
	md5 := strings.ToLower(text(m["md5"]))
	n := number(m["size"])
	res := "small"
	if has(m, "resolution") {
		res = text(m["resolution"])
	}
	if n < 1 || !validSHA1(sha) || !steadyResolution.MatchString(res) || has(m, "md5") && !steadyMD5.MatchString(md5) {
		return invalid()
	}
	if n > maxThumbnailBytes || n > s.opt.Config.Gallery.MaxFileBytes {
		return tooLarge()
	}
	group := text(it["groupId"])
	expected := Row{"id": id, "groupId": group, "resolution": res, "size": n, "sha1": sha, "md5": md5}
	if s.policy.CheckAliases(e.parts, expected, "thumb") != nil {
		return invalid()
	}
	if s.opt.StoreThumbnail == nil {
		return paused()
	}
	if len(s.pending) >= pendingLimit {
		return failure(503, reasonPendingFull)
	}
	target, _, err := s.binding(group)
	if err != nil {
		return s.bindingFailure()
	}
	charge, err := s.policy.reserve(n)
	if err != nil {
		return paused()
	}
	u := &pendingUpload{id: id, res: res, q: Query{AlbumID: group, SHA1: sha, Size: n}, md5: md5, target: target}
	if s.enqueue(u) != nil {
		s.policy.Release(charge)
		return paused()
	}

	// Keep the numeric resolution on the ticket, not on the wire slot key.
	slot := thumbSlot(res)
	kss := kssUpload(origin, u.token)
	local := Row{"stat": "OK", "urls": []string{text(kss["uploadUrl"])}, "contentCacheKey": u.token}
	maps.Copy(kss, local)
	local[slot] = Row{"meta": u.token, "is_existed": false}
	kss[slot] = Row{"upload_id": u.token, "uploadId": u.token, "meta": u.token, "is_existed": false, "kss": local}
	return ok(Row{"fileExists": false, "upload_id": u.token, "uploadId": u.token, "kss": kss,
		"storage": Row{"upload_id": u.token, "uploadId": u.token, "kss": kss}})
}

func (s *Service) commitThumb(ctx context.Context, u *pendingUpload) Response {
	if u.q.Size < 1 || u.q.Size > maxThumbnailBytes || int64(len(u.data)) != u.q.Size || s.opt.StoreThumbnail == nil || ctx.Err() != nil || s.checkPending(u) != nil {
		return paused()
	}
	file, err := s.opt.StoreThumbnail(ctx, u.id, u.res, u.data, u.q.SHA1, u.md5)
	it := s.state.Items[u.id]
	if err != nil || thumbFile(file) == "" || file == text(it["_fileId"]) || file == text(it["_cloudpierItemId"]) {
		return paused()
	}
	files := s.thumbnailFiles(ctx)
	if s.opt.Blobs != nil {
		f := files.file(file)
		if !validBlob(f, file) || f.Size != u.q.Size || f.SHA1 != u.q.SHA1 || f.MD5 != u.md5 || strings.EqualFold(f.SHA1, text(it["sha1"])) {
			return failure(503, "GALLERY_THUMB_INVALID")
		}
	}
	r := Row{}
	maps.Copy(r, s.state.Thumbnails[u.id])
	r[u.res] = file
	t := s.begin()
	t.thumbs(u.id, r)
	if s.save(ctx, t, func() error { return s.checkPending(u) }) != nil {
		return paused()
	}
	files.state = s.state // project the newly committed receipt with the same blob index
	return ok(Row{"thumbnailId": file, "sha1": u.q.SHA1, "size": u.q.Size, "content": thumbStatus(files.forItem(u.id))})
}
