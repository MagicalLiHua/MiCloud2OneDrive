package httpapi

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/gallery"
)

var errNativeInvalid = errors.New(gallery.ReasonNativeInvalid)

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
		return nil, errNativeInvalid
	}
	v, err := gallery.ParseUniqueJSON(raw)
	if err != nil {
		return nil, errNativeInvalid
	}
	if doc, ok := v.(gallery.Row); ok {
		if len(doc) != 1 && !(len(doc) == 2 && doc["version"] == json.Number("1")) {
			return nil, errNativeInvalid
		}
		v = doc["albums"]
	}
	rows, ok := v.([]any)
	if !ok {
		return nil, errNativeInvalid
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
			strings.IndexFunc(id, unicode.IsControl) >= 0 || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.IndexFunc(local, unicode.IsControl) >= 0 ||
			err != nil || bits < 0 || id != "" && seen[id] {
			return nil, errNativeInvalid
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
	return p.gallery.RolloutView()
}
