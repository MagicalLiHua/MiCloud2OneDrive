package onedrive

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/huali/m2od/internal/provider"
)

const (
	maxDeltaPages = 300
	maxDeltaItems = 50000
)

func (c *Client) validDeltaLink(raw, folderID, driveID string) bool {
	if !c.validFolderOpLink(raw, folderID, driveID, "delta") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for k := range u.Query() {
		switch k {
		case "token", "$skiptoken", "$deltatoken", "$top", "$select":
		default:
			return false
		}
	}
	return true
}

// DeltaFolder executes a full or incremental Graph /items/{id}/delta sync for
// one bound folder, returning only direct-child mutations and deletions.
// An expired checkpoint (HTTP 410) transparently resets to a fresh baseline.
func (c *Client) DeltaFolder(ctx context.Context, req provider.FolderRequest, deltaLink string, limit int) (provider.DeltaResult, *provider.Error) {
	clean, err := cleanRelPath(req.TargetPath)
	if err != nil || !validID(req.TargetParentID) || !validID(req.DriveID) {
		return provider.DeltaResult{}, fail(400, "delta", "invalid_request")
	}
	if limit <= 0 || limit > 999 {
		limit = 999
	}
	if deltaLink != "" && !c.validDeltaLink(deltaLink, req.TargetParentID, req.DriveID) {
		deltaLink = ""
	}
	reset := deltaLink == ""
	var targetURL string
	if reset {
		q := url.Values{
			"$top":    {strconv.Itoa(limit)},
			"$select": {graphSelect},
		}
		targetURL = c.driveBase() + "/items/" + url.PathEscape(req.TargetParentID) + "/delta?" + q.Encode()
	} else {
		targetURL = deltaLink
	}
	baseURL := targetURL

	seenLinks := make(map[string]bool)
	var items []provider.Item
	var deleted []string
	totalSeen := 0
	retriedReset := false
	for pageNo := 0; ; pageNo++ {
		if pageNo >= maxDeltaPages {
			return provider.DeltaResult{}, fail(502, "delta", "too_many_pages")
		}
		if seenLinks[targetURL] {
			return provider.DeltaResult{}, fail(502, "delta", "cursor_loop")
		}
		seenLinks[targetURL] = true
		var page struct {
			Value     []graphItem `json:"value"`
			NextLink  string      `json:"@odata.nextLink"`
			DeltaLink string      `json:"@odata.deltaLink"`
		}
		if le := c.graphCall(ctx, "delta", http.MethodGet, targetURL, nil, nil, http.StatusOK, &page); le != nil {
			// Expired delta token: restart once from a fresh baseline.
			if !reset && !retriedReset && le.Status == http.StatusGone {
				retriedReset = true
				reset = true
				items = nil
				deleted = nil
				totalSeen = 0
				clear(seenLinks)
				pageNo = -1
				q := url.Values{
					"$top":    {strconv.Itoa(limit)},
					"$select": {graphSelect},
				}
				targetURL = c.driveBase() + "/items/" + url.PathEscape(req.TargetParentID) + "/delta?" + q.Encode()
				baseURL = targetURL
				continue
			}
			return provider.DeltaResult{}, le
		}
		if page.NextLink != "" && page.DeltaLink != "" {
			return provider.DeltaResult{}, fail(502, "delta", "ambiguous_links")
		}
		for _, g := range page.Value {
			totalSeen++
			if totalSeen > maxDeltaItems {
				return provider.DeltaResult{}, fail(502, "delta", "too_many_items")
			}
			if !validID(g.ID) {
				return provider.DeltaResult{}, fail(412, "delta", "invalid_item_id")
			}
			if g.ID == req.TargetParentID {
				continue
			}
			// Deleted items and items moved out of this folder no longer belong
			// to its direct-children set.
			if g.Deleted != nil || (g.Parent.ID != "" && g.Parent.ID != req.TargetParentID) {
				if !reset {
					deleted = append(deleted, g.ID)
				}
				continue
			}
			if g.Parent.ID != req.TargetParentID || g.Parent.DriveID != req.DriveID {
				return provider.DeltaResult{}, fail(412, "delta", "binding_mismatch")
			}
			it, ierr := g.toItem("")
			if ierr != nil {
				return provider.DeltaResult{}, ierr
			}
			wantPath := clean + "/" + g.Name
			if it.Path != "" && it.Path != wantPath {
				return provider.DeltaResult{}, fail(412, "delta", "binding_mismatch")
			}
			it.Path = wantPath
			items = append(items, it)
		}
		if page.NextLink != "" {
			if !c.validDeltaLink(page.NextLink, req.TargetParentID, req.DriveID) || page.NextLink == baseURL {
				return provider.DeltaResult{}, fail(502, "delta", "invalid_continuation")
			}
			targetURL = page.NextLink
			continue
		}
		if !c.validDeltaLink(page.DeltaLink, req.TargetParentID, req.DriveID) {
			return provider.DeltaResult{}, fail(502, "delta", "invalid_deltalink")
		}
		return provider.DeltaResult{
			OK:         true,
			DriveID:    req.DriveID,
			FolderID:   req.TargetParentID,
			FolderPath: clean,
			DeltaLink:  page.DeltaLink,
			Reset:      reset,
			UpdatedAt:  time.Now().UnixMilli(),
			Items:      items,
			DeletedIDs: deleted,
		}, nil
	}
}
