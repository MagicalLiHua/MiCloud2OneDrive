package gallery

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/huali/m2od/internal/provider"
)

const (
	deltaCacheDirName   = "delta-cache"
	deltaCacheMaxBytes  = 32 << 20
	deltaCacheVersion   = 1
	deltaCacheRawMaxLen = 64 << 20
)

type persistedDeltaCache struct {
	Version   int                      `json:"version"`
	AlbumID   string                   `json:"albumId"`
	DriveID   string                   `json:"driveId"`
	FolderID  string                   `json:"folderId"`
	Path      string                   `json:"path"`
	DeltaLink string                   `json:"deltaLink"`
	Items     map[string]provider.Item `json:"items"`
}

func deltaCachePath(dir, album string) string {
	sum := sha256.Sum256([]byte("m2od-delta-v1:" + album))
	return filepath.Join(dir, deltaCacheDirName, hex.EncodeToString(sum[:])+".json.gz")
}

func deltaCacheDirOK(dir string, create bool) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	sub := filepath.Join(dir, deltaCacheDirName)
	if create {
		if err := os.Mkdir(sub, 0o700); err != nil && !os.IsExist(err) {
			return false
		}
	}
	st, err := os.Lstat(sub)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		return false
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid()
}

func loadDeltaDisk(dir, album, driveID, folderID, folderPath string) *folderDeltaCache {
	if !validAlbumID(album) || !deltaCacheDirOK(dir, false) {
		return nil
	}
	p := deltaCachePath(dir, album)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || st.Size() <= 0 || st.Size() > deltaCacheMaxBytes {
		return nil
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil || int64(len(raw)) > deltaCacheMaxBytes {
		return nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	defer gz.Close()
	body, err := io.ReadAll(io.LimitReader(gz, deltaCacheRawMaxLen+1))
	if err != nil || len(body) > deltaCacheRawMaxLen {
		return nil
	}
	var doc persistedDeltaCache
	if json.Unmarshal(body, &doc) != nil || doc.Version != deltaCacheVersion ||
		doc.AlbumID != album || doc.DriveID != driveID || doc.FolderID != folderID ||
		doc.Path != folderPath || doc.DeltaLink == "" || doc.Items == nil || len(doc.Items) > deltaMaxItemsPerDir {
		return nil
	}
	return &folderDeltaCache{
		driveID:   doc.DriveID,
		folderID:  doc.FolderID,
		path:      doc.Path,
		deltaLink: doc.DeltaLink,
		items:     doc.Items,
	}
}

func saveDeltaDisk(dir, album string, c *folderDeltaCache) bool {
	if c == nil || !validAlbumID(album) || !deltaCacheDirOK(dir, true) {
		return false
	}
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return false
	}
	doc := persistedDeltaCache{
		Version:   deltaCacheVersion,
		AlbumID:   album,
		DriveID:   c.driveID,
		FolderID:  c.folderID,
		Path:      c.path,
		DeltaLink: c.deltaLink,
		Items:     c.items,
	}
	if json.NewEncoder(gz).Encode(doc) != nil || gz.Close() != nil || buf.Len() > deltaCacheMaxBytes {
		return false
	}
	target := deltaCachePath(dir, album)
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return false
	}
	_, werr := f.Write(buf.Bytes())
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return false
	}
	return os.Rename(tmp, target) == nil
}

func removeDeltaDisk(dir, album string) {
	if !validAlbumID(album) || !deltaCacheDirOK(dir, false) {
		return
	}
	_ = os.Remove(deltaCachePath(dir, album))
}
