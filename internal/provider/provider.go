package provider

import (
	"context"
	"io"
)

// Error represents a sanitized provider failure with zero raw URLs or payloads.
type Error struct {
	Status     int
	Stage      string
	Code       string
	RetryAfter string
}

func (e *Error) Error() string {
	return e.Stage + ":" + e.Code
}

type Item struct {
	OK         bool   `json:"ok"`
	ItemID     string `json:"itemId"`
	DriveID    string `json:"driveId"`
	ParentID   string `json:"parentId"`
	FolderID   string `json:"folderId,omitempty"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	SHA1       string `json:"sha1Hash,omitempty"`
	QuickXor   string `json:"quickXor,omitempty"`
	SHA1Source string `json:"sha1Source,omitempty"`
	ETag       string `json:"eTag"`
	CTag       string `json:"cTag,omitempty"`
	IsFolder   bool   `json:"isFolder"`
	ChildCount int    `json:"childCount,omitempty"`
}

type ListOptions struct {
	FolderPath string
	Cursor     string
	Limit      int
	Refresh    bool
}

type ListResult struct {
	OK            bool   `json:"ok"`
	Complete      bool   `json:"complete"`
	Folder        string `json:"folder"`
	DriveID       string `json:"driveId"`
	FolderID      string `json:"folderId"`
	ParentID      string `json:"parentId"`
	RequestCursor string `json:"requestCursor"`
	Limit         int    `json:"limit"`
	Cursor        string `json:"cursor"`
	HasMore       bool   `json:"hasMore"`
	UpdatedAt     int64  `json:"updatedAt"`
	Items         []Item `json:"items"`
}

// DeltaResult describes one folder-scoped incremental listing snapshot.
// When Reset is true, callers must discard prior cached direct children and
// replace them with Items before trusting DeltaLink.
type DeltaResult struct {
	OK         bool     `json:"ok"`
	DriveID    string   `json:"driveId"`
	FolderID   string   `json:"folderId"`
	FolderPath string   `json:"folderPath"`
	DeltaLink  string   `json:"deltaLink"`
	Reset      bool     `json:"reset"`
	UpdatedAt  int64    `json:"updatedAt"`
	Items      []Item   `json:"items"`
	DeletedIDs []string `json:"deletedIds,omitempty"`
}

// DeltaFolderLister is an optional interface for providers supporting
// folder-scoped delta checkpoints (e.g. Microsoft Graph /items/{id}/delta).
type DeltaFolderLister interface {
	DeltaFolder(ctx context.Context, req FolderRequest, deltaLink string, limit int) (DeltaResult, *Error)
}

type FolderRequest struct {
	DriveID        string
	TargetParentID string
	TargetPath     string
	Create         bool
}

type PutSafeRequest struct {
	DriveID        string
	TargetParentID string
	TargetPath     string
	Name           string
	Size           int64
	SHA1           string
	Data           []byte
}

type UploadPin struct {
	DriveID        string
	TargetParentID string
	TargetPath     string
	Name           string
	Size           int64
	SHA1           string
}

type UploadSessionReply struct {
	OK                 bool     `json:"ok"`
	OperationID        string   `json:"operationId"`
	State              string   `json:"state"`
	Settled            bool     `json:"settled"`
	NextExpectedRanges []string `json:"nextExpectedRanges,omitempty"`
	Receipt            *Item    `json:"receipt,omitempty"`
}

type MoveRequest struct {
	ItemID           string
	DriveID          string
	ExpectedParentID string
	ExpectedName     string
	ExpectedSize     int64
	ExpectedSHA1     string
	ExpectedQuickXor string
	ExpectedETag     string
	ExpectedCTag     string
	TargetParentID   string
	TargetPath       string
}

type RenameRequest struct {
	ItemID       string
	DriveID      string
	ParentID     string
	ExpectedName string
	ExpectedPath string
	ExpectedETag string
	ExpectedCTag string
	NewName      string
}

type QuotaInfo struct {
	Total     int64  `json:"total"`
	Used      int64  `json:"used"`
	Remaining int64  `json:"remaining"`
	Backend   string `json:"backend"`
}

// StorageProvider is the backend-neutral interface consumed by all m2od-core
// protocol handlers (OneDrive in Phase 1; WebDAV/S3 planned for Phase 2).
type StorageProvider interface {
	Name() string
	Quota(ctx context.Context) (QuotaInfo, *Error)
	StatByID(ctx context.Context, itemID string) (Item, *Error)
	ResolveFolder(ctx context.Context, req FolderRequest) (Item, *Error)
	ListPage(ctx context.Context, opts ListOptions) (ListResult, *Error)
	OpenContent(ctx context.Context, itemID string, rangeHeader string) (io.ReadCloser, int, map[string]string, *Error)
	PutSafe(ctx context.Context, req PutSafeRequest) (Item, *Error)
	UploadBegin(ctx context.Context, opID string, pin UploadPin) (UploadSessionReply, *Error)
	UploadChunk(ctx context.Context, opID string, start, total int64, data []byte) (UploadSessionReply, *Error)
	UploadStatus(ctx context.Context, opID string) (UploadSessionReply, *Error)
	MoveSafe(ctx context.Context, req MoveRequest) (Item, *Error)
	RenameSafe(ctx context.Context, req RenameRequest) (Item, *Error)
	GetJSON(ctx context.Context, relPath string, out any) (bool, *Error)
	PutJSONAtomic(ctx context.Context, relPath string, value any) *Error
	PutBytes(ctx context.Context, relPath string, data []byte, expectedSHA1 string) *Error
}
