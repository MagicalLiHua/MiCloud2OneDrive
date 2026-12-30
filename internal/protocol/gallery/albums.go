package gallery

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

// AlbumReader must return a fresh native snapshot, not client POST fields.
type AlbumReader interface {
	ReadAlbums() ([]NativeAlbum, error)
}

type NativeAlbum struct {
	ServerID   string `json:"serverId"`
	Name       string `json:"name"`
	LocalPath  string `json:"localPath"`
	Attributes int64  `json:"attributes"`
}

// AlbumMap never caches the native switch or the private map across calls.
// Check returns a detached snapshot for compare-and-replace by Bind/Publish.
type AlbumMap struct {
	dir, file, root string
	reader          AlbumReader
	required        bool
}

func NewAlbumMap(dir, appRoot string, reader AlbumReader) *AlbumMap {
	if appRoot == "" {
		appRoot = "MiCloud"
	}
	return &AlbumMap{dir: filepath.Clean(dir), file: filepath.Join(dir, "gallery-albums.json"), root: appRoot + "/gallery/albums", reader: reader}
}

var (
	errAlbumMap     = errors.New("GALLERY_ALBUM_MAP")
	errAlbumTarget  = errors.New("GALLERY_ALBUM_TARGET")
	errAlbumReceipt = errors.New("GALLERY_ALBUM_RECEIPT")
	albumDigest     = regexp.MustCompile("^[a-f0-9]{64}$")
	albumTag        = regexp.MustCompile(`^("[!#-~]{1,512}"|[!#-~]{1,512})$`)
	legacyISOTime   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$`)
	legacyPosInt    = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	legacyNonNegInt = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,18})$`)
	reservedName    = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)|^desktop\.ini$|^~\$|_vti_`)
)

func validTag(s string) bool {
	return !strings.Contains(s, "*") && !strings.HasPrefix(s, "W/") && !strings.HasPrefix(s, "w/") && albumTag.MatchString(s)
}

func validProviderID(s string) bool {
	return s != "" && s != "." && !strings.Contains(s, "..") && utf8.ValidString(s) && len(s) <= 1024 &&
		!strings.ContainsAny(s, "/\\\uFFFD") && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// The stdlib has no NFC normalizer. Fail closed on combining sequences,
// decomposed Hangul and compatibility ideographs rather than treating an
// unnormalised alias as evidence that a name is vacant.
func foldable(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return r == utf8.RuneError || unicode.IsMark(r) || r >= 0x1100 && r <= 0x11ff ||
			r >= 0xf900 && r <= 0xfaff || r >= 0x2f800 && r <= 0x2fa1f
	}) < 0
}

var caseExpansions = strings.NewReplacer("ß", "ss", "ẞ", "ss", "ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl", "ﬃ", "ffi", "ﬄ", "ffl", "ﬅ", "st", "ﬆ", "st")

func fold(s string) string {
	return strings.ToLower(strings.ToUpper(caseExpansions.Replace(s)))
}

// Historical claims are not new destination segments, but still must be
// unambiguous names, never paths or unnormalised aliases.
func validClaimName(s string) bool {
	return s != "" && foldable(s) && !strings.ContainsAny(s, "/\\") && strings.IndexFunc(s, unicode.IsControl) < 0
}

func safeSegment(s string) bool {
	return validClaimName(s) && len(utf16.Encode([]rune(s))) <= 255 && strings.TrimSpace(s) == s &&
		!strings.ContainsAny(s, "\"*:<>?|") &&
		!strings.HasPrefix(s, ".") && !strings.HasSuffix(s, ".") && !strings.Contains(s, "..") && !reservedName.MatchString(s)
}

func validAlbumID(id string) bool { return validID(id) && id != "1000" }

func validAlbumPath(s string) bool {
	if !foldable(s) || strings.IndexFunc(s, unicode.IsControl) >= 0 || strings.Contains(s, "\\") {
		return false
	}
	parts := strings.Split(s, "/")
	if strings.EqualFold(parts[0], "Android") || strings.EqualFold(parts[0], "MIUI") {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (m *AlbumMap) native(albumID string) (Target, error) {
	if m == nil || m.reader == nil || !validAlbumID(albumID) {
		return Target{}, errAlbumTarget
	}
	rows, err := m.reader.ReadAlbums()
	if err != nil {
		return Target{}, errAlbumTarget
	}
	return m.nativeTarget(rows, albumID)
}

func (m *AlbumMap) nativeTarget(rows []NativeAlbum, albumID string) (Target, error) {
	for _, s := range strings.Split(m.root, "/") {
		if !safeSegment(s) {
			return Target{}, errAlbumTarget
		}
	}
	var a NativeAlbum
	for _, r := range rows {
		if r.ServerID == albumID {
			if a.ServerID != "" {
				return Target{}, errAlbumTarget
			}
			a = r
		}
	}
	if a.ServerID == "" || a.Attributes&1 != 1 || a.Attributes&16 != 0 || !safeSegment(a.Name) || !validAlbumPath(a.LocalPath) {
		return Target{}, errAlbumTarget
	}
	name, local := fold(a.Name), fold(a.LocalPath)
	for _, r := range rows {
		if r.ServerID == albumID {
			continue
		}
		if !foldable(r.LocalPath) || fold(r.LocalPath) == local || r.ServerID != "" && (!foldable(r.Name) || fold(r.Name) == name) {
			return Target{}, errAlbumTarget
		}
	}
	return Target{DisplayName: a.Name, AlbumLocalFile: a.LocalPath, TargetPath: m.root + "/" + a.Name}, nil
}

func albumName(a Row) string {
	name, _ := a["fileName"].(string)
	if name == "" {
		name, _ = a["name"].(string)
	}
	return name
}

func (m *AlbumMap) Check(state *State, albumID string) (Target, AlbumData, error) {
	t, err := m.native(albumID)
	if err != nil || state == nil {
		return Target{}, AlbumData{}, errAlbumTarget
	}
	data, err := m.read()
	if err != nil {
		return Target{}, AlbumData{}, err
	}
	return checkBinding(state, albumID, t, data)
}

func checkBinding(state *State, albumID string, t Target, data AlbumData) (Target, AlbumData, error) {
	var err error
	a := state.Albums[albumID]
	if a["status"] != "custom" || text(a["id"]) != albumID || a["groupId"] != nil && text(a["groupId"]) != albumID ||
		privateAlbum(a) || albumName(a) != t.DisplayName {
		return Target{}, AlbumData{}, errAlbumTarget
	}
	desc := a["description"]
	if s, ok := desc.(string); ok {
		desc, err = ParseUniqueJSON([]byte(s))
		if err != nil {
			return Target{}, AlbumData{}, errAlbumTarget
		}
	}
	d, _ := desc.(Row)
	local, _ := d["localFile"].(string)
	if !foldable(local) || fold(local) != fold(t.AlbumLocalFile) {
		return Target{}, AlbumData{}, errAlbumTarget
	}
	for id, other := range state.Albums {
		name := albumName(other)
		if id != albumID && other["status"] == "custom" && (!foldable(name) || fold(name) == fold(t.DisplayName)) {
			return Target{}, AlbumData{}, errAlbumTarget
		}
	}
	for id, pin := range data.Albums {
		if id == albumID {
			if pin.DisplayName != t.DisplayName {
				return Target{}, AlbumData{}, errAlbumTarget
			}
			t.DriveID, t.FolderID = pin.DriveID, pin.FolderID
		} else if fold(pin.DisplayName) == fold(t.DisplayName) {
			return Target{}, AlbumData{}, errAlbumTarget
		}
	}
	return t, data, nil
}

func validAlbumData(d AlbumData) bool {
	if d.Version != 1 || d.Albums == nil || d.Published == nil {
		return false
	}
	ids, names := map[string]bool{}, map[string]bool{}
	var drive string
	for id, a := range d.Albums {
		name := fold(a.DisplayName)
		if !validAlbumID(id) || !safeSegment(a.DisplayName) || !validProviderID(a.DriveID) || !validProviderID(a.FolderID) ||
			drive != "" && drive != a.DriveID || ids[a.FolderID] || names[name] ||
			(a.ListingSeal != "" && !albumDigest.MatchString(a.ListingSeal)) {
			return false
		}
		drive = a.DriveID
		ids[a.FolderID], names[name] = true, true
	}
	for key, p := range d.Published {
		if _, ok := d.Albums[p.AlbumID]; !ok || !albumDigest.MatchString(key) || !validProviderID(p.ID) ||
			ids[p.ID] || !validTag(p.ETag) || !validTag(p.CTag) {
			return false
		}
		ids[p.ID] = true
	}
	return true
}

const albumMapLimit = 8 << 20

func albumJSON(v any) ([]byte, error) {
	// JSON.stringify enumerates array-index keys in ascending numeric
	// order before ordinary keys. Go's lexical map order puts "10" before "2".
	if d, ok := v.(AlbumData); ok {
		ids := slices.Collect(maps.Keys(d.Albums))
		slices.SortFunc(ids, func(a, b string) int {
			if len(a) != len(b) {
				return len(a) - len(b)
			}
			return strings.Compare(a, b)
		})
		var ab bytes.Buffer
		ab.WriteByte('{')
		for i, id := range ids {
			if !validAlbumID(id) {
				return nil, errAlbumMap
			}
			if i != 0 {
				ab.WriteByte(',')
			}
			ab.WriteString(`"` + id + `":`)
			value, err := albumJSON(d.Albums[id])
			if err != nil {
				return nil, err
			}
			ab.Write(bytes.TrimSuffix(value, []byte{'\n'}))
		}
		ab.WriteByte('}')
		v = struct {
			Version   int                     `json:"version"`
			Albums    json.RawMessage         `json:"albums"`
			Published map[string]PublishedPin `json:"published"`
		}{d.Version, ab.Bytes(), d.Published}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return jsSeparators(b.Bytes()), err
}

// The original single writer used JSON.stringify: pin maps can be in
// insertion order, not necessarily sorted. Require the exact compact encoding
// of each key and typed value in that order; never collapse duplicate keys.
func decodeAlbumPins[T any](raw json.RawMessage) (map[string]T, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if delim, err := dec.Token(); err != nil || delim != json.Delim('{') {
		return nil, errAlbumMap
	}
	out := map[string]T{}
	var lastIndex int64
	for dec.More() {
		start := dec.InputOffset()
		if len(out) > 0 {
			start++ // comma
		}
		k, err := dec.Token()
		key, ok := k.(string)
		_, dup := out[key]
		// Both map key domains are ASCII digits or hex, never escapes.
		if err != nil || !ok || dup || dec.InputOffset()-start != int64(len(key)+2) {
			return nil, errAlbumMap
		}
		const notIndex = 1<<32 - 1
		idx := number(key)
		if idx < 0 || idx >= notIndex {
			idx = notIndex
		}
		if idx < lastIndex {
			return nil, errAlbumMap
		}
		lastIndex = idx
		start = dec.InputOffset() + 1 // colon
		var value T
		if dec.Decode(&value) != nil {
			return nil, errAlbumMap
		}
		encoded, err := albumJSON(value)
		if err != nil || !bytes.Equal(raw[start:dec.InputOffset()], bytes.TrimSuffix(encoded, []byte("\n"))) {
			return nil, errAlbumMap
		}
		out[key] = value
	}
	return out, nil
}

func decodeAlbumMap(raw []byte) (AlbumData, error) {
	var doc struct {
		Version   int             `json:"version"`
		Albums    json.RawMessage `json:"albums"`
		Published json.RawMessage `json:"published"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Version != 1 {
		return AlbumData{}, errAlbumMap
	}
	encoded, err := albumJSON(doc)
	if err != nil || !bytes.Equal(raw, encoded) {
		return AlbumData{}, errAlbumMap
	}
	albums, err := decodeAlbumPins[AlbumPin](doc.Albums)
	if err != nil {
		return AlbumData{}, err
	}
	published, err := decodeAlbumPins[PublishedPin](doc.Published)
	d := AlbumData{Version: 1, Albums: albums, Published: published}
	if err != nil || !validAlbumData(d) {
		return AlbumData{}, errAlbumMap
	}
	return d, nil
}

// ValidateAlbumMap checks the existing private map, including canonical encoding,
// without bootstrapping a missing file or acquiring a writer lock.
func ValidateAlbumMap(dir string) error {
	m := NewAlbumMap(dir, "", nil)
	m.required = true
	_, err := m.read()
	return err
}

func (m *AlbumMap) read() (AlbumData, error) {
	if dir, err := os.Lstat(m.dir); err != nil || !dir.IsDir() || !filepath.IsAbs(m.dir) {
		return AlbumData{}, errAlbumMap
	}
	fi, err := os.Lstat(m.file)
	if !m.required && errors.Is(err, os.ErrNotExist) {
		return AlbumData{Version: 1, Albums: map[string]AlbumPin{}, Published: map[string]PublishedPin{}}, nil
	}
	if err != nil || fi.Mode() != 0600 || int(fi.Sys().(*syscall.Stat_t).Gid) != os.Getgid() {
		return AlbumData{}, errAlbumMap
	}
	raw, err := config.ReadPrivateFile(m.file, albumMapLimit)
	after, statErr := os.Lstat(m.file)
	if err != nil || statErr != nil || !os.SameFile(fi, after) || after.Mode() != 0600 ||
		after.Size() != int64(len(raw)) || fi.Size() != after.Size() || fi.ModTime() != after.ModTime() {
		return AlbumData{}, errAlbumMap
	}
	return decodeAlbumMap(raw)
}

// The lock is exclusive across processes. Never remove a stale lock from a
// crashed writer or replace a map changed since the provider proof was made.
func (m *AlbumMap) write(before, next AlbumData) error {
	if dir, err := os.Lstat(m.dir); err != nil || !dir.IsDir() || !filepath.IsAbs(m.dir) {
		return errAlbumMap
	}
	if !validAlbumData(before) || !validAlbumData(next) {
		return errAlbumMap
	}
	raw, err := albumJSON(next)
	if err != nil || len(raw) > albumMapLimit {
		return errAlbumMap
	}
	lock := m.file + ".lock"
	f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errAlbumMap
	}
	defer f.Close()
	defer os.Remove(lock)
	prev, err := m.read()
	if err != nil || !maps.Equal(prev.Albums, before.Albums) || !maps.Equal(prev.Published, before.Published) {
		return errAlbumMap
	}
	if config.WritePrivateFile(m.file, raw) != nil {
		return errAlbumMap
	}
	saved, err := m.read()
	if err != nil || !maps.Equal(saved.Albums, next.Albums) || !maps.Equal(saved.Published, next.Published) {
		return errAlbumMap
	}
	return nil
}

// Bind pins one newly resolved destination. It never creates a folder or
// changes the ID or display name of a previously mapped album.
func (m *AlbumMap) Bind(albumID string, target Target, before AlbumData) error {
	t, err := m.native(albumID)
	if _, exists := before.Albums[albumID]; err != nil || before.Albums == nil || exists {
		return errAlbumTarget
	}
	t.DriveID, t.FolderID = target.DriveID, target.FolderID
	if t != target {
		return errAlbumTarget
	}
	next := before
	next.Albums = maps.Clone(before.Albums)
	next.Albums[albumID] = AlbumPin{DriveID: t.DriveID, FolderID: t.FolderID, DisplayName: t.DisplayName}
	return m.write(before, next)
}

// Publish persists an independently verified content receipt, not the
// initial upload response. A stale or already occupied pin is a hold.
func (m *AlbumMap) Publish(q Query, item provider.Item, before AlbumData) error {
	t, err := m.native(q.AlbumID)
	a, bound := before.Albums[q.AlbumID]
	key := receiptKey(q)
	_, published := before.Published[key]
	if err != nil || !bound || published || before.Published == nil || !safeSegment(q.FileName) ||
		!foldable(q.AlbumLocalFile) || fold(q.AlbumLocalFile) != fold(t.AlbumLocalFile) ||
		!validSHA1(q.SHA1) || q.SHA1 != strings.ToLower(q.SHA1) || q.Size <= 0 || q.Size > config.HardMaxFile ||
		!item.OK || item.IsFolder || item.DriveID != a.DriveID || item.ParentID != a.FolderID || t.DisplayName != a.DisplayName ||
		item.Name != q.FileName || item.Path != t.TargetPath+"/"+q.FileName || len(utf16.Encode([]rune(item.Path))) > 400 ||
		item.SHA1 != q.SHA1 || item.Size != q.Size {
		return errAlbumReceipt
	}
	next := before
	next.Published = maps.Clone(before.Published)
	next.Published[key] = PublishedPin{AlbumID: q.AlbumID, ID: item.ItemID, ETag: item.ETag, CTag: item.CTag}
	return m.write(before, next)
}
