package gallery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

const (
	ReasonNativeInvalid = "GALLERY_NATIVE_INVALID"
	reasonAlbumUnbound  = "GALLERY_ALBUM_UNBOUND"
	reasonClaimsInvalid = "GALLERY_CLAIMS_INVALID"
	reasonIntentHeld    = "GALLERY_INTENT_HELD"
	reasonPendingFull   = "GALLERY_PENDING_FULL"
)

// Readiness reports local admission gates, not a provider health check. Before
// Load, only native and pin data are available; no ledger read is initiated.
type Readiness struct {
	ConfiguredMode string `json:"configuredMode"`
	EffectiveMode  string `json:"effectiveMode"`
	Reason         string `json:"reason,omitempty"`
}

func (s *Service) Readiness() Readiness { r, _ := s.inspect(false); return r }

// Reinit releases only a startup hold. It never remints the boot root,
// resets counters, or modifies any pending upload, intent or journal.
func (s *Service) Reinit() Readiness { r, _ := s.inspect(true); return r }

func (s *Service) inspect(reinit bool) (Readiness, Row) {
	r := Readiness{ConfiguredMode: s.opt.Config.Gallery.Mode, EffectiveMode: "off"}
	deny := func(reason string) (Readiness, Row) { r.Reason = reason; return r, offView() }
	if r.ConfiguredMode != "steady" {
		return deny("GALLERY_CONFIG_OFF")
	}
	if s.closed.Load() {
		return deny("GALLERY_CLOSED")
	}
	root, err := s.lookup.currentRoot()
	if err != nil {
		return deny("GALLERY_ROOT_INVALID")
	}
	data, err := s.albums.read()
	if err != nil {
		return deny("GALLERY_MAP_INVALID")
	}
	pinnedNames := make(map[string]string, len(data.Albums))
	for id, pin := range data.Albums {
		pinnedNames[fold(pin.DisplayName)] = id
		if pin.DriveID != root.DriveID || pin.FolderID == root.FolderID {
			return deny("GALLERY_MAP_INVALID")
		}
	}
	for _, pin := range data.Published {
		if pin.ID == root.FolderID {
			return deny("GALLERY_MAP_INVALID")
		}
	}
	if s.opt.AlbumReader == nil {
		return deny(ReasonNativeInvalid)
	}
	rows, err := s.opt.AlbumReader.ReadAlbums()
	if err != nil {
		return deny(ReasonNativeInvalid)
	}
	if s.opt.Provider == nil {
		return deny("GALLERY_PROVIDER_UNAVAILABLE")
	}
	// FileStore.Read takes an exclusive nonblocking lock, which would
	// compete with publication. The host's ledger.SteadyIntent uses the
	// same path in DataDir; alternate stores can supply their own probe.
	probe, ok := s.opt.Intents.(interface{ IntentPresent() bool })
	if !ok {
		probe = FileStore{Dir: s.opt.Config.DataDir}
	}
	if probe.IntentPresent() {
		r.Reason = reasonIntentHeld
		if view := s.intentResumeView(rows, data); view != nil {
			return r, view
		}
		return r, offView()
	}
	v := s.snapshot.Load()
	if v != nil && v.claimsErr != nil {
		return deny(reasonClaimsInvalid)
	}
	if v != nil && v.count >= pendingLimit {
		return deny(reasonPendingFull)
	}
	mode := s.policy.View()
	if mode["mode"] != "steady" {
		return deny("GALLERY_POLICY_DENIED")
	}
	sawBlocked := false
	ready := false
	for _, a := range rows {
		id := a.ServerID
		if !validAlbumID(id) || s.policy.excluded[id] || a.Attributes&1 == 0 || a.Attributes&16 != 0 {
			continue
		}
		if v != nil && v.state != nil && v.state.Albums[id] == nil {
			continue
		}
		if owner := pinnedNames[fold(a.Name)]; owner != "" && owner != id {
			continue
		}
		if pin, ok := data.Albums[id]; ok && pin.DisplayName != a.Name {
			continue
		}
		t, e := s.albums.nativeTarget(rows, id)
		if e != nil {
			continue
		}
		if v != nil && v.state != nil {
			if _, _, e = checkBinding(v.state, id, t, data); e != nil {
				continue
			}
		}
		if v != nil && v.blocked[id] {
			sawBlocked = true
			continue
		}
		ready = true
		break
	}
	if !ready {
		if sawBlocked {
			return deny(reasonClaimsInvalid)
		}
		return deny(reasonAlbumUnbound)
	}
	if reinit {
		s.bootHold.Store(false)
	}
	if s.bootHold.Load() {
		return deny("GALLERY_REINIT_REQUIRED")
	}
	if v != nil && len(v.blocked) > 0 {
		ex, _ := mode["excludedAlbumIds"].([]string)
		seen := make(map[string]bool, len(ex))
		for _, id := range ex {
			seen[id] = true
		}
		var added []string
		for id := range v.blocked {
			if !seen[id] {
				added = append(added, id)
			}
		}
		slices.Sort(added)
		mode["excludedAlbumIds"] = append(append([]string{}, ex...), added...)
	}
	r.EffectiveMode = "steady"
	return r, mode
}

func (s *Service) bindingFailure() Response {
	if reason := s.Readiness().Reason; reason != "" {
		return failure(503, reason)
	}
	return failure(503, reasonAlbumUnbound)
}

// intentResumeView breaks the deadlock where a held steady intent turns
// GET /local/gallery/rollout into mode="off", preventing Gallery from ever
// retrying the one in-flight item needed for reconcile(). It emits a strict
// single-tuple mode="rows" selector only when gallery-steady.intent matches
// one exact bound upload state and journal on disk.
func (s *Service) intentResumeView(rows []NativeAlbum, data AlbumData) Row {
	if s.bootHold.Load() || s.policy.View()["mode"] != "steady" {
		return nil
	}
	dir := s.opt.Config.DataDir
	rawIntent, err := config.ReadPrivateFile(filepath.Join(dir, "gallery-steady.intent"), 256)
	if err != nil {
		return nil
	}
	intent := strings.TrimSpace(string(rawIntent))
	if !streamDigest(intent) {
		return nil
	}
	matches, err := filepath.Glob(filepath.Join(dir, "gallery-upload-*.state"))
	if err != nil {
		return nil
	}
	nativeByID := make(map[string]NativeAlbum, len(rows))
	for _, a := range rows {
		if validAlbumID(a.ServerID) && a.Attributes&1 == 1 && a.Attributes&16 == 0 {
			nativeByID[a.ServerID] = a
		}
	}
	for _, path := range matches {
		raw, rerr := config.ReadPrivateFile(path, 64<<10)
		if rerr != nil {
			continue
		}
		var rec struct {
			OperationID string             `json:"operationId"`
			Pin         provider.UploadPin `json:"pin"`
			Phase       string             `json:"phase"`
		}
		if json.Unmarshal(raw, &rec) != nil || !streamDigest(rec.OperationID) || !validStreamPin(rec.Pin) {
			continue
		}
		switch rec.Phase {
		case "active", "pending", "verifying", "committed":
		default:
			continue
		}
		journalPath := filepath.Join(dir, "stream-journals", rec.OperationID+".journal")
		if info, jerr := os.Lstat(journalPath); jerr != nil || !info.Mode().IsRegular() {
			continue
		}
		for albumID, pin := range data.Albums {
			if pin.DriveID != rec.Pin.DriveID || pin.FolderID != rec.Pin.TargetParentID {
				continue
			}
			nat, ok := nativeByID[albumID]
			if !ok || s.policy.excluded[albumID] || s.albums.root+"/"+pin.DisplayName != rec.Pin.TargetPath {
				continue
			}
			if v := s.snapshot.Load(); v != nil && v.blocked[albumID] {
				continue
			}
			for _, kind := range []string{"video", "image"} {
				if intent == digestTuple(albumID, nat.LocalPath, rec.Pin.Name, rec.Pin.Size, rec.Pin.SHA1, kind, rec.Pin.DriveID, rec.Pin.TargetPath, pin.DisplayName, rec.Pin.TargetParentID) {
					return Row{
						"mode":             "rows",
						"allowedAlbumIds":  []string{albumID},
						"excludedAlbumIds": []string{},
						"dedupOnly":        true,
						"allowChanges":     false,
						"allowedDigests": []Row{
							{"albumId": albumID, "sha1": rec.Pin.SHA1, "size": rec.Pin.Size},
						},
					}
				}
			}
		}
	}
	return nil
}
