package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/gallery"
)

// NativeAlbumSnapshot reads a host-exported inventory from the private data
// directory. Accept a NativeAlbum array or {"version":1,"albums":[...]}.
// Reopen on every check: deletion or replacement revokes the prior snapshot.
type NativeAlbumSnapshot struct {
	DataDir string
}

func (s NativeAlbumSnapshot) ReadAlbums() ([]gallery.NativeAlbum, error) {
	path := filepath.Join(s.DataDir, "gallery-native-albums.json")
	raw, err := config.ReadPrivateFile(path, 8<<20)
	if err != nil {
		return nil, err
	}
	v, err := gallery.ParseUniqueJSON(raw)
	if err != nil {
		return nil, err
	}
	if doc, ok := v.(gallery.Row); ok {
		if len(doc) != 1 && !(len(doc) == 2 && doc["version"] == json.Number("1")) {
			return nil, os.ErrInvalid
		}
		v = doc["albums"]
	}
	rows, ok := v.([]any)
	if !ok {
		return nil, os.ErrInvalid
	}
	out := make([]gallery.NativeAlbum, 0, len(rows))
	seen := make(map[string]bool)
	for _, entry := range rows {
		row, _ := entry.(gallery.Row)
		id, idOK := row["serverId"].(string)
		name, nameOK := row["name"].(string)
		local, localOK := row["localPath"].(string)
		attr, _ := row["attributes"].(json.Number)
		bits, err := attr.Int64()
		if len(row) != 4 || !idOK || !nameOK || !localOK || name == "" || local == "" ||
			err != nil || bits < 0 || id != "" && seen[id] {
			return nil, os.ErrInvalid
		}
		seen[id] = true
		out = append(out, gallery.NativeAlbum{ServerID: id, Name: name, LocalPath: local, Attributes: bits})
	}
	return out, nil
}

func galleryReady(dir string, reader gallery.AlbumReader) bool {
	if reader == nil || !galleryPinsReady(dir) {
		return false
	}
	rows, err := reader.ReadAlbums()
	return err == nil && len(rows) > 0
}

func (p *protocols) rollout() gallery.Row {
	view := p.gallery.RolloutView()
	if view["mode"] == "steady" && !galleryReady(p.dir, p.reader) {
		return gallery.Row{"mode": "off", "allowedAlbumIds": []string{}, "excludedAlbumIds": []string{}}
	}
	return view
}
