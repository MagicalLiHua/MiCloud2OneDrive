package gallery

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
)

var errSteadyDenied = errors.New("GALLERY_STEADY_DENIED")

const maxSafeInteger = 1<<53 - 1

// SteadyPolicy owns admission counters, not upload tickets. The kill switch
// applies even to previously admitted work, whereas limits only apply when
// issuing a new grant. In particular, a full minute must not strand a commit.
type SteadyPolicy struct {
	cfg      config.GalleryConfig
	dir      string
	now      func() time.Time
	excluded map[string]bool

	mu          sync.Mutex
	events      []admission
	minute, day int
	bytes, last int64
	serial      uint64
}

type admission struct {
	at, size int64
	serial   uint64
}

func NewSteadyPolicy(c config.GalleryConfig, dir string, now func() time.Time) (*SteadyPolicy, error) {
	cfg := config.Config{Gallery: c}
	cfg.ApplyDefaults()
	c = cfg.Gallery
	if (c.Mode != "off" && c.Mode != "steady") || c.MaxItemsPerMinute < 1 || c.MaxItemsPerMinute > 600 ||
		c.MaxFileBytes < 1 || c.MaxFileBytes > config.HardMaxFile || c.MaxBytesPerDay < 1 ||
		c.MaxBytesPerDay > maxSafeInteger || len(c.ExcludedAlbumIDs) > 256 {
		return nil, errSteadyDenied
	}
	excluded := make(map[string]bool, len(c.ExcludedAlbumIDs))
	for _, id := range c.ExcludedAlbumIDs {
		if !validID(id) || excluded[id] {
			return nil, errSteadyDenied
		}
		excluded[id] = true
	}
	c.ExcludedAlbumIDs = append([]string(nil), c.ExcludedAlbumIDs...)
	if now == nil {
		now = time.Now
	}
	return &SteadyPolicy{cfg: c, dir: filepath.Clean(dir), now: now, excluded: excluded}, nil
}

// Active never opens a sentinel: a dangling symlink, directory or FIFO also
// disables writes. A missing (or symlinked) data directory is not clearance.
func (p *SteadyPolicy) Active() error {
	if p == nil || p.cfg.Mode != "steady" || !filepath.IsAbs(p.dir) {
		return errSteadyDenied
	}
	if info, err := os.Lstat(p.dir); err != nil || !info.IsDir() {
		return errSteadyDenied
	}
	if _, err := os.Lstat(filepath.Join(p.dir, "gallery-steady.disabled")); !errors.Is(err, os.ErrNotExist) {
		return errSteadyDenied
	}
	return nil
}

func (p *SteadyPolicy) AllowAlbum(id string) error {
	if p.Active() != nil || !validID(id) || id == "1000" || p.excluded[id] {
		return errSteadyDenied
	}
	return nil
}

func (p *SteadyPolicy) AllowChanges() bool {
	return p.Active() == nil && p.cfg.AllowChanges
}

// Reserve charges an item even for a metadata change (size zero). Advance
// both half-open windows in amortized O(1), clamping backwards clock steps.
func (p *SteadyPolicy) Reserve(size int64) error {
	_, err := p.reserve(size)
	return err
}

func (p *SteadyPolicy) reserve(size int64) (admission, error) {
	if p.Active() != nil || size < 0 || size > p.cfg.MaxFileBytes {
		return admission{}, errSteadyDenied
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.advance(size, true); err != nil {
		return admission{}, err
	}
	return p.events[len(p.events)-1], nil
}

// Release rolls back only the single writer's most recent provisional charge.
// A stale or repeated refund cannot consume another equal-sized admission.
func (p *SteadyPolicy) Release(a admission) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := len(p.events) - 1
	if i < p.day || a.size <= 0 || a.size > p.bytes || p.events[i] != a {
		return
	}
	p.events = p.events[:i]
	p.minute = min(p.minute, i)
	p.bytes -= a.size
}

// View is a detached public projection; observing the remaining budget does
// not consume a ticket or strand an already admitted upload.
func (p *SteadyPolicy) View() Row {
	if p.Active() == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.advance(0, false) == nil {
			return Row{"mode": "steady", "allowedAlbumIds": []string{}, "excludedAlbumIds": append([]string{}, p.cfg.ExcludedAlbumIDs...), "allowChanges": p.cfg.AllowChanges, "dedupOnly": false}
		}
	}
	return offView()
}
func offView() Row {
	return Row{"mode": "off", "allowedAlbumIds": []string{}, "excludedAlbumIds": []string{}}
}

func (p *SteadyPolicy) advance(size int64, charge bool) error {
	now := p.now().UnixMilli()
	if now < 0 {
		return errSteadyDenied
	}
	p.last = max(now, p.last)
	for p.minute < len(p.events) && p.events[p.minute].at <= p.last-time.Minute.Milliseconds() {
		p.minute++
	}
	for p.day < len(p.events) && p.events[p.day].at <= p.last-(24*time.Hour).Milliseconds() {
		p.bytes -= p.events[p.day].size
		p.day++
	}
	if p.day >= 1024 && p.day*2 >= len(p.events) {
		p.events = p.events[:copy(p.events, p.events[p.day:])]
		p.minute -= p.day
		p.day = 0
	}
	if len(p.events)-p.minute >= p.cfg.MaxItemsPerMinute || p.bytes >= p.cfg.MaxBytesPerDay ||
		size > p.cfg.MaxBytesPerDay-p.bytes {
		return errSteadyDenied
	}
	if !charge {
		return nil
	}
	p.serial++
	p.events = append(p.events, admission{p.last, size, p.serial})
	p.bytes += size
	return nil
}

var (
	steadyMD5        = regexp.MustCompile("^[A-Fa-f0-9]{32}$")
	steadyResolution = regexp.MustCompile("^(small|medium|large|[1-9][0-9]{0,4})$")
)

func aliasScalar(v any) bool {
	switch v.(type) {
	case string:
		return validID(text(v))
	case json.Number, float64, int, int64:
		return validID(text(v)) && number(v) > 0 && number(v) <= maxSafeInteger
	}
	return false
}

func aliasObject(v any) (Row, error) {
	v = decode(v)
	switch list := v.(type) {
	case []any:
		if len(list) != 1 {
			return nil, errSteadyDenied
		}
		v = decode(list[0])
	case []Row:
		if len(list) != 1 {
			return nil, errSteadyDenied
		}
		v = list[0]
	}
	r, ok := v.(Row)
	if !ok || r == nil {
		return nil, errSteadyDenied
	}
	return r, nil
}

// CheckAliases checks distinct unmerged request envelopes (params, data,
// content) against trusted canonical fields. KSS and thumbnail envelopes
// may repeat their parent's metadata, but cannot override it. Embedded JSON
// strings get the same duplicate-key checks as the outer request.
func (p *SteadyPolicy) CheckAliases(parts []Row, expected Row, operation string) error {
	stage, _ := p.checkAliasesDiag(parts, expected, operation)
	if stage != "" {
		return errSteadyDenied
	}
	return nil
}

func (p *SteadyPolicy) checkAliasesDiag(parts []Row, expected Row, operation string) (string, string) {
	roots := len(parts)
	if roots == 0 || roots > 3 {
		return "alias_roots", ""
	}
	parts = append([]Row(nil), parts...)
	md5 := text(expected["md5"])
	seenCommitMeta := false
	seenCommitMetas := false
	for i := 0; i < len(parts); i++ {
		r := parts[i]
		if r == nil {
			return "alias_nil_part", ""
		}
		seen := map[string]bool{}
		for key, v := range r {
			canonical := key
			switch key {
			case "encryptInfo", "replaceId", "replaceSha1", "secretKey", "isHidden", "isSecret", "isPrivate", "isEncrypted",
				"verifyOnly", "recordKey", "toAlbumId", "folderId", "driveId", "targetPath", "targetParentId",
				"allowCreate", "allowChanges", "dedupOnly", "allowedDigests":
				return "alias_forbidden", key
			case "data":
				if i != 0 {
					return "alias_nested_data", key
				}
				continue
			case "content":
				if _, mixed := r["data"]; mixed || i >= roots {
					return "alias_nested_content", key
				}
				continue
			case "thumbnailInfos", "requestThumbMeta", "kss", "commitMetas", "kssCommit", "commit_metas", "commit_meta":
				allowed := operation == "commit"
				if key == "thumbnailInfos" || key == "requestThumbMeta" {
					allowed = operation == "thumb"
				} else if key == "kss" && operation == "media" {
					allowed = true
				}
				if !allowed || len(parts) >= 16 {
					return "alias_unexpected_nested", key
				}
				nested, err := aliasObject(v)
				if err != nil {
					return "alias_nested_obj", key
				}
				parts = append(parts, nested)
				if key == "commit_metas" {
					if seenCommitMetas {
						return "alias_dup_canonical", key
					}
					seenCommitMetas = true
					canonical = "commit_metas"
				} else if key == "commit_meta" {
					if seenCommitMeta {
						return "alias_dup_canonical", key
					}
					seenCommitMeta = true
					canonical = "commit_meta"
				}
			case "groupId", "albumId", "id", "itemId", "galleryItemId", "tag", "size":
				switch key {
				case "albumId":
					canonical = "groupId"
				case "itemId", "galleryItemId":
					canonical = "id"
				}
				if !aliasScalar(v) || text(v) != text(expected[canonical]) {
					return "alias_scalar_mismatch", key
				}
			case "sha1":
				s, ok := v.(string)
				if !ok || !validSHA1(strings.ToLower(s)) || !strings.EqualFold(s, text(expected[key])) {
					return "alias_sha1_mismatch", key
				}
			case "md5":
				s, ok := v.(string)
				if !ok || !steadyMD5.MatchString(s) || (md5 != "" && !strings.EqualFold(s, md5)) {
					return "alias_md5_mismatch", key
				}
				md5 = s
			case "resolution":
				if !steadyResolution.MatchString(text(v)) || text(v) != text(expected[key]) {
					return "alias_res_mismatch", key
				}
			case "fileName", "file_name", "uploadId", "upload_id", "file_meta", "meta":
				canonical = "uploadId"
				if key == "fileName" || key == "file_name" {
					canonical = "fileName"
				}
				s, ok := v.(string)
				if !ok || s == "" || s != text(expected[canonical]) {
					return "alias_string_mismatch", key
				}
			default:
				continue
			}
			if seen[canonical] {
				return "alias_dup_canonical", key
			}
			seen[canonical] = true
		}
	}
	return "", ""
}
