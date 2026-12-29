package gallery

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const prefix = "/mic/gallery/v3"

var (
	shareRoute = regexp.MustCompile(`^/user/full/album/[0-9]+/(sharer|shareurl|websharelink)`)
	albumRoute = regexp.MustCompile(`^/user/full/album/([1-9][0-9]{0,17})(?:/(rename|delete))?$`)
	itemRoute  = regexp.MustCompile(`^/user/full/(video/)?([1-9][0-9]{0,17})(?:/(storage|playinfo|create/thumbnail|commit/thumbnail|thumbnail/info|delete))?$`)
	moveRoute  = regexp.MustCompile(`^/user/full/(image|video)/([1-9][0-9]{0,17})/(?:(hide|unhide)/)?(move|copy)$`)
	digits     = regexp.MustCompile(`^[0-9]{1,19}$`)
)

func pick(src Row, keys ...string) Row {
	r := Row{}
	for _, k := range keys {
		if v, found := src[k]; found {
			r[k] = v
		}
	}
	return r
}
func active(r Row) bool { return r != nil && r["status"] != "deleted" && r["status"] != "purged" }
func privateRecord(r Row) bool {
	for _, k := range []string{"isHidden", "hidden", "secretKey", "isSecret", "secret", "isPrivate", "isSecretAlbum", "isHiddenAlbum", "isEncrypted"} {
		if truthy(r[k]) {
			return true
		}
	}
	if n := number(r["attributes"]); r["attributes"] != nil && (n < 0 || n&16 != 0) {
		return true
	}
	if v := r["encryptInfo"]; truthy(v) {
		if m, ok := v.(Row); !ok || len(m) > 0 {
			return true
		}
	}
	return r["status"] == "hidden" || r["status"] == "secret"
}
func privateAlbum(r Row) bool {
	if text(r["id"]) == "1000" || privateRecord(r) {
		return true
	}
	description := object(r["description"])
	if str, ok := r["description"].(string); ok && strings.HasPrefix(strings.TrimSpace(str), "{") && description == nil {
		// Do not turn an ambiguous or damaged privacy descriptor into public data.
		return true
	}
	return privateRecord(description)
}

func formatAlbum(a Row) Row {
	r := maps.Clone(a)
	id := text(a["id"])
	r["id"], r["albumId"], r["name"], r["type"] = id, id, albumName(a), "group"
	r["groupId"] = fallback(a["groupId"], id)
	r["status"] = fallback(a["status"], "custom")
	r["tag"] = max(0, number(a["tag"]))
	return r
}
func (s *Service) formatItem(it Row, files *thumbnailProjection) Row {
	id := text(it["id"])
	var thumbs Row
	if active(it) && len(s.state.Thumbnails[id]) > 0 {
		thumbs = files.forItem(id)
	}
	return formatItem(it, thumbs)
}

func formatItem(it, thumbs Row) Row {
	r := maps.Clone(it)
	id := text(it["id"])
	r["id"], r["groupId"], r["type"] = id, fallback(it["groupId"], "1"), fallback(it["type"], "image")
	r["status"] = fallback(it["status"], "custom")
	r["tag"] = max(0, number(it["tag"]))
	delete(r, "thumbStatus")
	if thumbs != nil {
		r["thumbStatus"] = thumbStatus(thumbs)
	}
	return r
}

// The hidden endpoint contains only explicit hidden records. Private album
// membership suppresses ordinary rows but never expands the hidden stream.
func galleryPullProjection(albums map[string]Row, p Row, hidden bool) ([]Row, func(Row) bool) {
	all := text(p["returnHiddenData"]) == "true" || p["returnHiddenData"] == true || p["returnHiddenType"] == "all"
	denied := map[string]bool{}
	visible := []Row{}
	if !hidden {
		for key, a := range albums {
			if !all && (key == "1000" || privateAlbum(a)) {
				denied[key] = true
				denied[text(a["id"])] = true
				continue
			}
			visible = append(visible, a)
		}
	}
	return visible, func(it Row) bool {
		group := fallback(it["groupId"], "1")
		explicit := group == "1000" || truthy(it["isHidden"])
		if hidden {
			return explicit
		}
		return all || (!explicit && !denied[group] && !privateRecord(it))
	}
}

func fallback(v any, def string) string {
	if s := text(v); s != "" {
		return s
	}
	return def
}

func (s *Service) previewSnapshot(ctx context.Context) (*thumbnailProjection, Response) {
	// Published states are copy-on-write. Pin the immutable revision and
	// blob reader together, then page and probe without holding the writer.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || ctx.Err() != nil {
		return nil, paused()
	}
	s.expire()
	if err := s.load(ctx); err != nil {
		return nil, failure(502, "INVALID_GALLERY_STATE")
	}
	return s.thumbnailFiles(ctx), Response{}
}

func (s *Service) pull(ctx context.Context, sub string, p Row) Response {
	files, failure := s.previewSnapshot(ctx)
	if files == nil {
		return failure
	}
	albums, includes := galleryPullProjection(files.state.Albums, p, sub == "/user/full/hide")
	albumOnly := sub == "/user/full/album_v2"
	trash := sub == "/user/full/deleted/list"
	byID := albumOnly && has(p, "syncId")
	field, cursor := "tag", fallback(p["syncTag"], "0")
	if byID {
		field, cursor = "id", text(p["syncId"])
	}
	after, err := strconv.ParseUint(cursor, 10, 64)
	if err != nil || !digits.MatchString(cursor) {
		return invalid()
	}
	limit := number(p["limit"])
	if limit <= 0 {
		limit = 100
	}
	limit = min(200, limit)
	type entry struct {
		row   Row
		key   int64
		album bool
	}
	list := []entry{}
	total := 0
	add := func(r Row, isAlbum bool) {
		total++
		if n := number(r[field]); n >= 0 && uint64(n) > after {
			list = append(list, entry{r, n, isAlbum})
		}
	}
	if albumOnly || (!trash && (p["returnSystemAlbum"] == true || p["returnSystemAlbum"] == "true")) {
		for _, a := range albums {
			if !byID || active(a) {
				add(a, true)
			}
		}
	}
	if !albumOnly {
		for _, it := range files.state.Items {
			if includes(it) && (!trash || it["status"] == "deleted") {
				add(it, false)
			}
		}
	}
	slices.SortFunc(list, func(a, b entry) int {
		if d := cmp.Compare(a.key, b.key); d != 0 {
			return d
		}
		return strings.Compare(text(a.row["id"]), text(b.row["id"]))
	})
	last := int64(len(list)) <= limit
	page := list[:min(int64(len(list)), limit)]
	rows := make([]Row, len(page))
	next := strconv.FormatUint(after, 10)
	lastID := "0"
	var ids []string
	for _, e := range page {
		id := text(e.row["id"])
		if !e.album && active(e.row) && len(files.state.Thumbnails[id]) > 0 {
			ids = append(ids, id)
		}
	}
	thumbs := files.page(ids)
	if ctx.Err() != nil {
		return paused()
	}
	for i, entry := range page {
		if entry.album {
			rows[i] = formatAlbum(entry.row)
		} else {
			rows[i] = formatItem(entry.row, thumbs[text(entry.row["id"])])
		}
		next = text(entry.key)
		lastID = text(entry.row["id"])
	}
	if byID {
		return ok(Row{"albums": rows, "lastPage": last, "syncTag": fallback(p["syncTag"], "0"), "syncAlbumId": next})
	}
	out := Row{"lastPage": last, "syncTag": next}
	if trash {
		out["total"] = total
	} else {
		out["syncInfo"] = "v3:" + next
	}
	if albumOnly {
		out["albums"] = rows
		out["syncAlbumId"] = lastID
	} else {
		out["content"] = rows
	}
	return ok(out)
}

func aux(method, base, sub string, p Row) Response {
	get := method == "GET"
	if base == "/mic/gallery/virtual/v1" && method == "POST" && (sub == "/album/sync" || sub == "/media/sync") {
		if sub == "/album/sync" && p["type"] != "PEOPLE" && p["type"] != "PEOPLE_GROUP" || sub == "/media/sync" && p["type"] != "PEOPLE_MEDIA" {
			return unsupported()
		}
		for k := range p {
			if k != "type" && k != "syncToken" && k != "limit" {
				return unsupported()
			}
		}
		if _, yes := p["syncToken"].(string); !yes || !validID(text(p["limit"])) || len(text(p["limit"])) > 9 {
			return invalid()
		}
		return ok(Row{"records": []any{}, "hasMore": false, "syncToken": p["syncToken"]})
	}
	empty := Row{"albums": []any{}, "content": []any{}, "lastPage": true, "syncTag": fallback(p["syncTag"], "0"), "syncInfo": ""}
	if base != prefix {
		if !get {
			return unsupported()
		}
		return ok(empty)
	}
	if strings.HasPrefix(sub, "/user/share/") || shareRoute.MatchString(sub) {
		if !get {
			return unsupported()
		}
		if sub == "/user/share/album/changes" {
			for k, key := range map[string]string{"sharerlist": "mySharerListsTag", "albumlist": "albumListTag", "albuminfo": "albumInfoTag", "imagelist": "imageListTag"} {
				empty[k] = Row{"entries": []any{}, "lastPage": true, "syncTag": fallback(p[key], "0")}
			}
		} else if sub == "/user/share/album" || strings.HasSuffix(sub, "/sharer") {
			empty["list"], empty["tag"] = []any{}, fallback(p["updateTag"], "0")
		} else {
			return unsupported()
		}
		return ok(empty)
	}
	switch sub {
	case "/user/cardinfo":
		if !get {
			return unsupported()
		}
		cursor := fallback(p["syncTag"], "0")
		if has(p, "syncTag") {
			cursor = text(p["syncTag"])
		}
		if _, e := strconv.ParseInt(cursor, 10, 64); e != nil || !digits.MatchString(cursor) {
			return invalid()
		}
		extra := ""
		if has(p, "syncExtraInfo") {
			var yes bool
			extra, yes = p["syncExtraInfo"].(string)
			if !yes {
				return invalid()
			}
		}
		return ok(Row{"galleryCards": []any{}, "lastPage": true, "syncTag": cursor, "syncExtraInfo": extra})
	case "/user/upgrade":
		if get {
			return ok(Row{"full": "v3:" + text(max(0, number(p["syncTag"]))), "share": "", "oneshare": ""})
		}
	case "/user/privilege/info":
		return ok(Row{"vip": false, "trashRetentionDays": 30, "size": 0})
	case "/user/scene/config":
		return ok(Row{"configs": []any{}})
	case "/user/profile/basic":
		return ok(Row{"list": []any{}, "profile": Row{}, "status": "normal"})
	case "/user/full/video/slim/updateprofile":
		return unsupported()
	}
	if strings.HasSuffix(sub, "/thumbnail/failure") {
		return unsupported()
	}
	return Response{}
}

// Handle implements the protocol router contract. origin is the trusted
// loopback listener, never a URL supplied in Gallery parameters.
func (s *Service) Handle(ctx context.Context, method, pathname string, params Row, origin string) (Response, bool) {
	if pathname == "/mic/gallery/v2.1/user/full_v2" {
		return failure(501, "legacy repair unavailable"), true
	}
	base := ""
	for _, v := range []string{prefix, "/mic/gallery/share/v2", "/mic/gallery/face/v1", "/mic/gallery/search/v1", "/mic/gallery/virtual/v1"} {
		if pathname == v || strings.HasPrefix(pathname, v+"/") {
			base = v
			break
		}
	}
	if base == "" {
		return Response{}, false
	}
	sub := strings.TrimPrefix(pathname, base)
	if method != "GET" && method != "POST" {
		return failure(405, "method not allowed"), true
	}
	p, err := ownParams(params)
	if err != nil {
		return invalid(), true
	}
	if r := checkPayload(p, 0); r.StatusCode != 0 {
		if base == prefix && method == "POST" {
			s.dropRejectedCommit(sub, p)
		}
		return r, true
	}
	if r := aux(method, base, sub, p); r.StatusCode != 0 {
		return r, true
	}
	e, valid := unpack(p, sub == "/user/full/batchpurge" || sub == "/user/full/batchrecovery")
	if !valid {
		return invalid(), true
	}
	if sub == "/user/thumbnails" {
		files, failure := s.previewSnapshot(ctx)
		if files == nil {
			return failure, true
		}
		return files.thumbnails(e, strings.TrimSuffix(origin, "/")), true
	}
	if method == "GET" {
		switch sub {
		case "/user/full", "/user/full/hide", "/user/full/album_v2", "/user/full/deleted/list":
			return s.pull(ctx, sub, p), true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || ctx.Err() != nil {
		return paused(), true
	}
	s.expire()
	if method == "POST" {
		if s.active() != nil {
			// A disabled service must not retain staged bytes for a later commit.
			for token := range s.pending {
				_ = s.discard(token)
			}
			if reason := s.Readiness().Reason; reason != "" {
				return failure(503, reason), true
			}
			return paused(), true
		}
		if sub == "/user/full" || sub == "/user/full/video" {
			n := number(e.content["size"])
			if n > s.opt.Config.Gallery.MaxFileBytes || n > bufferLimit && (s.opt.Stages == nil || s.opt.Journals == nil || s.opt.Provider == nil) {
				return tooLarge(), true
			}
		}
	}
	if err := s.load(ctx); err != nil {
		return failure(502, "INVALID_GALLERY_STATE"), true
	}
	return s.owner(ctx, method, sub, p, e, strings.TrimSuffix(origin, "/")), true
}

func (s *Service) owner(ctx context.Context, method, sub string, p Row, e envelope, origin string) Response {
	post := method == "POST"
	if sub == "/user/setting" {
		return s.setting(ctx, e, post)
	}
	if post {
		switch sub {
		case "/user/full", "/user/full/video":
			return s.startMedia(ctx, e, sub == "/user/full/video", origin)
		case "/user/full/batchpurge", "/user/full/batchrecovery":
			return s.trash(ctx, e, strings.HasSuffix(sub, "purge"))
		case "/user/full/album":
			return s.album(ctx, e, "", "")
		}
		if m := albumRoute.FindStringSubmatch(sub); m != nil {
			return s.album(ctx, e, m[1], m[2])
		}
		if m := moveRoute.FindStringSubmatch(sub); m != nil {
			return s.move(ctx, e, m[1], m[2], m[3], m[4])
		}
	}
	if m := itemRoute.FindStringSubmatch(sub); m != nil {
		video, id, op := m[1] != "", m[2], m[3]
		if post {
			switch op {
			case "storage":
				return s.commit(ctx, e, id, video, false)
			case "commit/thumbnail":
				if !video {
					return s.commit(ctx, e, id, false, true)
				}
			case "create/thumbnail":
				if !video {
					return s.startThumb(e, id, origin)
				}
			case "delete", "":
				if !video || op == "delete" {
					return s.edit(ctx, e, id, video, op == "delete")
				}
			}
		} else {
			it := s.state.Items[id]
			if s.visibleItem(id) == nil || video && it["type"] != "video" {
				return missing()
			}
			switch op {
			case "thumbnail/info":
				if !video {
					return s.thumbInfo(ctx, id, text(p["resolution"]), origin)
				}
			case "playinfo", "storage":
				if op == "playinfo" && !video {
					return missing()
				}
				link, file := origin+"/cloudpier-content/"+id, id
				size, sha, md := max(0, number(it["size"])), text(it["sha1"]), text(it["md5"])
				if has(it, "_fileId") {
					file = thumbFile(it["_fileId"])
					if file == "" || s.opt.Blobs == nil || has(it, "_cloudpierItemId") || has(it, "_cloudpierReuse") {
						return missing()
					}
					f, err := s.opt.Blobs.GetFile(ctx, file)
					if err != nil || !validBlob(f, file) || has(it, "size") && number(it["size"]) != f.Size ||
						has(it, "sha1") && !strings.EqualFold(sha, f.SHA1) || has(it, "md5") && !strings.EqualFold(md, f.MD5) {
						return missing()
					}
					size, sha, md = f.Size, f.SHA1, f.MD5
					link = origin + "/kss/download/" + url.PathEscape(file)
				} else if _, err := providerRef(it); err != nil {
					return missing()
				}
				if op == "playinfo" {
					return ok(Row{"play_url": link, "playUrl": link, "url": link, "size": size, "sha1": sha, "md5": md})
				}
				kss := Row{"downloadUrl": link, "block_urls": []string{link}, "file_meta": file, "size": size, "sha1": sha, "md5": md}
				return ok(Row{"kss": kss, "storage": Row{"kss": kss}, "size": size, "sha1": sha, "md5": md})
			}
		}
	}
	return failure(404, "unknown gallery route")
}
