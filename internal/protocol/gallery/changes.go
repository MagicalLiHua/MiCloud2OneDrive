package gallery

import (
	"context"
	"maps"
	"strings"
)

func (s *Service) binding(id string) (Target, AlbumData, error) {
	if s.active() != nil || s.policy.AllowAlbum(id) != nil {
		return Target{}, AlbumData{}, errPaused
	}
	if s.opt.Provider != nil {
		if _, err := s.lookup.currentRoot(); err != nil {
			return Target{}, AlbumData{}, errPaused
		}
	}
	return s.albums.Check(s.state, id)
}

func (s *Service) authorizeGroups(groups map[string]bool) (func() error, error) {
	if !s.policy.AllowChanges() {
		return nil, errPaused
	}
	targets := map[string]Target{}
	for id := range groups {
		t, _, err := s.binding(id)
		if err != nil {
			return nil, errPaused
		}
		targets[id] = t
	}
	guard := func() error {
		for id, expected := range targets {
			t, _, err := s.binding(id)
			if err != nil || t != expected {
				return errPaused
			}
		}
		return nil
	}
	return guard, s.policy.Reserve(0)
}

func matchRevision(e envelope, r Row) bool {
	for _, keys := range [][]string{{"id", "galleryItemId", "itemId"}, {"tag"}} {
		value, unique := e.field(keys...)
		if !unique {
			return false
		}
		for _, part := range e.parts {
			for _, key := range keys {
				if has(part, key) && (!aliasScalar(value) || text(value) != text(r[keys[0]])) {
					return false
				}
			}
		}
	}
	return true
}

func parseIDs(raw any, tagged bool) ([]Row, bool) {
	var values []any
	if s, yes := raw.(string); yes && !tagged && !strings.HasPrefix(strings.TrimSpace(s), "[") {
		if strings.Count(s, ",") >= 200 {
			return nil, false
		}
		for _, part := range strings.Split(s, ",") {
			values = append(values, part)
		}
	} else {
		values = array(raw)
	}
	if len(values) == 0 || len(values) > 200 {
		return nil, false
	}
	seen := map[string]bool{}
	rows := make([]Row, 0, len(values))
	for _, v := range values {
		r := Row{"id": v}
		if tagged {
			r, _ = v.(Row)
			if len(r) != 2 || !aliasScalar(r["tag"]) {
				return nil, false
			}
		}
		id := text(r["id"])
		if !aliasScalar(r["id"]) || seen[id] {
			return nil, false
		}
		seen[id] = true
		rows = append(rows, r)
	}
	return rows, true
}

func (s *Service) trash(ctx context.Context, e envelope, purge bool) Response {
	if !s.policy.AllowChanges() {
		return paused()
	}
	c := e.content
	if has(c, "ids") == has(c, "content") || s.policy.CheckAliases(e.parts, Row{}, "change") != nil {
		return invalid()
	}
	v := c["content"]
	if has(c, "ids") {
		v = c["ids"]
	}
	rows, valid := parseIDs(v, has(c, "content"))
	if !valid {
		return invalid()
	}
	groups := map[string]bool{}
	for _, row := range rows {
		id := text(row["id"])
		r := s.state.Items[id]
		if r == nil {
			return missing()
		}
		group := text(r["groupId"])
		if r["status"] != "deleted" || has(row, "tag") && text(row["tag"]) != text(r["tag"]) {
			return failure(409, "stale trash revision")
		}
		if !purge && !active(s.state.Albums[group]) {
			return failure(409, "restore album first")
		}
		if privateRecord(r) {
			return paused()
		}
		groups[group] = true
	}
	guard, err := s.authorizeGroups(groups)
	if err != nil {
		return paused()
	}
	// Tombstones keep the underlying receipt and continue to reserve the
	// provider ID, name and digest. There is no provider deletion here.
	t := s.begin()
	changed := make([]Row, 0, len(rows))
	for _, row := range rows {
		r := maps.Clone(t.Items[text(row["id"])])
		if purge {
			r["status"] = "purged"
		} else {
			r["status"] = "custom"
			delete(r, "deleteTime")
		}
		r["dateModified"] = s.opt.Now().UnixMilli()
		t.upsert(r, false)
		changed = append(changed, r)
	}
	if s.save(ctx, t, guard) != nil {
		return paused()
	}
	files := s.thumbnailFiles(ctx)
	for i, row := range changed {
		changed[i] = s.formatItem(row, files)
	}
	return ok(Row{"content": changed, "succList": changed, "count": len(changed)})
}

func (s *Service) edit(ctx context.Context, e envelope, id string, video, remove bool) Response {
	if !s.policy.AllowChanges() {
		return paused()
	}
	r := s.state.Items[id]
	if !active(r) || video && r["type"] != "video" {
		return missing()
	}
	if !matchRevision(e, r) {
		return conflict()
	}
	for _, u := range s.pending {
		if u.id == id {
			return conflict()
		}
	}
	if privateRecord(r) || r["status"] != "custom" {
		return paused()
	}
	expected := pick(r, "id", "tag", "groupId", "fileName")
	if s.opt.OwnerEdits && !remove && has(e.content, "fileName") {
		expected["fileName"] = e.content["fileName"]
	}
	if s.policy.CheckAliases(e.parts, expected, "change") != nil {
		return invalid()
	}
	now := s.opt.Now().UnixMilli()
	next := maps.Clone(r)
	if remove {
		next["status"], next["deleteTime"] = "deleted", now
	} else {
		updates := pick(e.content, "fileName", "title", "description", "dateTaken", "geoInfo", "location", "exifInfo", "isFavorite", "specialTypeFlags", "address", "extraGPS")
		if len(updates) == 0 {
			return invalid()
		}
		if v, ok := updates["fileName"]; ok {
			n, _ := v.(string)
			if !safeSegment(n) {
				return invalid()
			}
			if n != r["fileName"] && has(r, "_cloudpierItemId") {
				return conflict()
			}
		}
		maps.Copy(next, updates)
	}
	guard, err := s.authorizeGroups(map[string]bool{text(r["groupId"]): true})
	if err != nil {
		return paused()
	}
	next["dateModified"] = now
	t := s.begin()
	t.upsert(next, false)
	if s.save(ctx, t, guard) != nil {
		return paused()
	}
	return ok(Row{"content": s.formatItem(next, s.thumbnailFiles(ctx))})
}

func (s *Service) setting(ctx context.Context, e envelope, post bool) Response {
	if post {
		if !s.opt.OwnerEdits || !s.policy.AllowChanges() {
			return paused()
		}
		changes := pick(e.content, "itemList", "extraConfig")
		if len(changes) == 0 {
			return invalid()
		}
		for _, v := range changes {
			list, ok := v.([]any)
			if !ok {
				return invalid()
			}
			for _, item := range list {
				r, _ := item.(Row)
				name, _ := r["name"].(string)
				if name == "" {
					return invalid()
				}
			}
		}
		if s.policy.Reserve(0) != nil {
			return paused()
		}
		t := s.begin()
		t.Setting = maps.Clone(t.Setting)
		maps.Copy(t.Setting, changes)
		if s.save(ctx, t, nil) != nil {
			return paused()
		}
	}
	data := Row{"itemList": []any{}, "extraConfig": []any{}}
	maps.Copy(data, s.state.Setting)
	return ok(data)
}

func (s *Service) album(ctx context.Context, e envelope, id, op string) Response {
	if !s.opt.OwnerEdits || !s.policy.AllowChanges() {
		return paused()
	}
	c := e.content
	if has(c, "name") && has(c, "fileName") {
		return invalid()
	}
	name := strings.TrimSpace(albumName(c))
	if (id == "" || op == "rename" || has(c, "name") || has(c, "fileName")) && !safeSegment(name) {
		return invalid()
	}
	now := s.opt.Now().UnixMilli()
	var next Row
	if id == "" {
		if has(c, "id") || has(c, "groupId") || has(c, "albumId") {
			return invalid()
		}
		appKey, _ := c["appKey"].(string)
		for _, a := range s.state.Albums {
			if active(a) && (appKey != "" && a["appKey"] == appKey || fold(albumName(a)) == fold(name)) {
				if privateAlbum(a) || s.policy.AllowAlbum(text(a["id"])) != nil {
					return paused()
				}
				return ok(Row{"content": formatAlbum(a)})
			}
		}
		id = s.nextID()
		next = pick(c, "description", "coverImageId", "faceId", "appKey", "renderInfos", "dateTaken")
		if number(next["dateTaken"]) <= 0 {
			next["dateTaken"] = now
		}
		next["id"], next["groupId"], next["fileName"], next["type"], next["status"] = id, id, name, "group", "custom"
	} else {
		a := s.state.Albums[id]
		if !active(a) {
			return failure(404, "album not found")
		}
		if !matchRevision(e, a) {
			return failure(409, "stale album revision")
		}
		if privateAlbum(a) {
			return paused()
		}
		next = maps.Clone(a)
		if op == "delete" {
			for _, r := range s.state.Items {
				if active(r) && text(r["groupId"]) == id {
					return failure(409, "album not empty")
				}
			}
			for _, u := range s.pending {
				if u.q.AlbumID == id {
					return failure(409, "album not empty")
				}
			}
			next["status"] = "deleted"
		} else {
			updates := pick(c, "description", "coverImageId", "faceId", "renderInfos", "dateTaken")
			if name != "" {
				for key, other := range s.state.Albums {
					if key != id && active(other) && fold(albumName(other)) == fold(name) {
						return failure(409, "album already exists")
					}
				}
				updates["fileName"] = name
			}
			if len(updates) == 0 {
				return invalid()
			}
			maps.Copy(next, updates)
		}
	}
	if s.policy.AllowAlbum(id) != nil || privateAlbum(next) || s.policy.Reserve(0) != nil {
		return paused()
	}
	next["dateModified"] = now
	t := s.begin()
	t.upsert(next, true)
	if s.save(ctx, t, nil) != nil {
		return paused()
	}
	return ok(Row{"content": formatAlbum(next)})
}

func (s *Service) move(ctx context.Context, e envelope, kind, id, visibility, op string) Response {
	if !s.opt.OwnerEdits || !s.policy.AllowChanges() {
		return paused()
	}
	src := s.state.Items[id]
	if !active(src) || src["type"] != kind {
		return missing()
	}
	if !matchRevision(e, src) {
		return conflict()
	}
	dest, unique := e.field("toAlbumId", "groupId", "albumId")
	if !unique {
		return invalid()
	}
	if dest == nil && visibility == "hide" {
		dest = "1000"
	}
	if !aliasScalar(dest) {
		return invalid()
	}
	to, from := text(dest), text(src["groupId"])
	if (visibility == "hide") != (to == "1000") || (visibility == "unhide") != (from == "1000") || op == "move" && to == from {
		return conflict()
	}
	if to != "1000" && to != "1" && to != "2" && !active(s.state.Albums[to]) {
		return failure(404, "destination not found")
	}
	if truthy(src["secretKey"]) {
		return paused()
	}
	groups := map[string]bool{}
	for _, group := range []string{from, to} {
		if group != "1000" {
			groups[group] = true
		}
	}
	guard, err := s.authorizeGroups(groups)
	if err != nil {
		return paused()
	}
	t := s.begin()
	target := maps.Clone(src)
	target["groupId"], target["dateModified"] = to, s.opt.Now().UnixMilli()
	if visibility != "" {
		target["isHidden"] = visibility == "hide"
	}
	if op == "copy" {
		newID := s.nextID()
		if newID == "" {
			return paused()
		}
		target["id"] = newID
	}
	t.upsert(target, false)
	if thumbs := t.Thumbnails[id]; op == "copy" && len(thumbs) > 0 {
		t.thumbs(text(target["id"]), maps.Clone(thumbs))
	}
	if s.save(ctx, t, guard) != nil {
		return paused()
	}
	return ok(Row{"content": s.formatItem(target, s.thumbnailFiles(ctx))})
}
