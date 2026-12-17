package syncstate

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
)

// Conflict kind identifiers persisted on ConflictState.Kind.
const (
	ConflictMarkers  = "markers"
	ConflictVersions = "versions"
	ConflictMissing  = "missing"
)

// Singleton keys stored in the `meta` object store.
const (
	MetaKeySyncRoot    = "syncRoot"
	MetaKeyChangeToken = "changeToken"
	MetaKeyEngineState = "engineState"
	MetaKeyClientID    = "clientId"
	MetaKeySession     = "session"
	MetaKeyRetryPaths  = "retryPaths"
	// MetaKeyDriveAccount holds DriveAccountMeta. ResetSyncScope and ClearAll keep
	// it, because the OAuth token it describes outlives both.
	MetaKeyDriveAccount = "driveAccount"
)

// Initial sync session lifecycle states persisted in SessionMeta.State.
const (
	SessionStatePending = "pending"
	SessionStateRunning = "running"
	SessionStateDone    = "done"
)

// Initial sync policy choices persisted in SessionMeta.Policy.
const (
	InitialPolicyMerge       = "merge"
	InitialPolicyPreferDrive = "preferDrive"
	InitialPolicyPreferLocal = "preferLocal"
)

// ResetSyncScopeMetaKeys are the meta rows Store.ResetSyncScope deletes.
var ResetSyncScopeMetaKeys = []string{MetaKeySyncRoot, MetaKeyChangeToken, MetaKeySession, MetaKeyRetryPaths}

// ClearAllMetaKeys are the meta rows Store.ClearAll deletes: every row except
// MetaKeyDriveAccount.
var ClearAllMetaKeys = []string{MetaKeySyncRoot, MetaKeyChangeToken, MetaKeyEngineState, MetaKeyClientID, MetaKeySession, MetaKeyRetryPaths}

// FileRecord represents one logical Obsidian file, its last-synced baseline,
// observed local and Drive versions, and any active manual conflict flag.
type FileRecord struct {
	Path          string              `json:"path"`
	MimeType      string              `json:"mimeType"`
	LastSynced    *SyncedBaseline     `json:"lastSynced,omitempty"`
	Local         *LocalFileState     `json:"local,omitempty"`
	DriveVersions []DriveVersionState `json:"driveVersions,omitempty"`
	DriveFileIDs  []string            `json:"driveFileIds,omitempty"`
	Conflict      *ConflictState      `json:"conflict,omitempty"`
	UpdatedAtMs   int64               `json:"updatedAtMs"`
}

// SyncedBaseline captures the last cleanly synchronized state between local and Drive.
type SyncedBaseline struct {
	DriveFileID          string `json:"driveFileId"`
	LastSyncedRevisionID string `json:"lastSyncedRevisionId"`
	MD5                  string `json:"md5"`
	SHA256               string `json:"sha256"`
	Size                 int64  `json:"size"`
	LocalMtimeMs         int64  `json:"localMtimeMs"`
	DriveModifiedTime    string `json:"driveModifiedTime"`
	SyncedAtMs           int64  `json:"syncedAtMs"`
	// Write is the write stamp of the baseline revision, whoever uploaded it,
	// copied from the Drive head in the same PutFile that advances the baseline;
	// nil when that revision carried none. MigrateFilePath keeps it unchanged.
	Write *Stamp `json:"write,omitempty"`
}

// AuthoredBy reports whether this client (by its clientId) wrote the baseline
// revision. It is false for a baseline without a write stamp.
func (b *SyncedBaseline) AuthoredBy(clientID string) bool {
	return b != nil && b.Write != nil && clientID != "" && b.Write.Client == clientID
}

// Stamp records which client made a change to a Drive file and which revision it
// started from. One type serves write stamps (Drive appProperties vsw, vsb) and
// trash stamps (vst, vstb); the Drive client method decides which keys it is
// written to.
type Stamp struct {
	// Client is the clientId of the client that wrote or trashed the file.
	Client string `json:"client"`
	// Base is the headRevisionId the change started from; "" on create.
	Base string `json:"base,omitempty"`
}

// Clone returns a copy of s, or nil for nil.
func (s *Stamp) Clone() *Stamp {
	if s == nil {
		return nil
	}
	c := *s
	return &c
}

// LocalFileState caches the last observed local vault stat and checksums.
type LocalFileState struct {
	Size        int64  `json:"size"`
	MtimeMs     int64  `json:"mtimeMs"`
	MD5         string `json:"md5"`
	SHA256      string `json:"sha256"`
	DeletedAtMs int64  `json:"deletedAtMs,omitempty"`
}

// DriveVersionState captures metadata for one Google Drive file version at Path.
// Multiple entries model duplicate-named Drive files sharing the same path.
type DriveVersionState struct {
	FileID         string `json:"fileId"`
	ParentID       string `json:"parentId"`
	Name           string `json:"name"`
	MimeType       string `json:"mimeType"`
	ModifiedTime   string `json:"modifiedTime"`
	Size           int64  `json:"size"`
	MD5            string `json:"md5"`
	SHA256         string `json:"sha256"`
	HeadRevisionID string `json:"headRevisionId"`
	Trashed        bool   `json:"trashed,omitempty"`
	// ExplicitlyTrashed is true when the file itself was trashed, false when it
	// only inherits Trashed from a folder.
	ExplicitlyTrashed bool `json:"explicitlyTrashed,omitempty"`
	// Write and Trash are the stamps last seen on Drive; nil means no stamp
	// (changed outside the plugin, or never trashed).
	Write *Stamp `json:"write,omitempty"`
	Trash *Stamp `json:"trash,omitempty"`
}

// ConflictState flags a file requiring manual user resolution in ReconcileView.
type ConflictState struct {
	Kind         string `json:"kind"` // ConflictMarkers | ConflictVersions | ConflictMissing
	DetectedAtMs int64  `json:"detectedAtMs"`
	Summary      string `json:"summary"`
}

// FolderRecord maps a Google Drive folder ID to its parent and vault-relative path.
type FolderRecord struct {
	DriveFolderID string `json:"driveFolderId"`
	ParentID      string `json:"parentId"`
	Name          string `json:"name"`
	Path          string `json:"path"` // "" for configured sync root; e.g. "Notes/Work"
	Trashed       bool   `json:"trashed,omitempty"`
	ModifiedTime  string `json:"modifiedTime"`
}

// SyncRootMeta records the resolved Google Drive VaultShare root folder IDs.
type SyncRootMeta struct {
	VaultShareFolderID string `json:"vaultShareFolderId"`
	RootFolderID       string `json:"rootFolderId"`
	RootFolderName     string `json:"rootFolderName"`
}

// ChangeTokenMeta records the persisted Drive changes.list cursor.
type ChangeTokenMeta struct {
	StartPageToken string `json:"startPageToken"`
	UpdatedAtMs    int64  `json:"updatedAtMs"`
}

// EngineStateMeta persists whether conflict resolution is paused by the user.
type EngineStateMeta struct {
	Paused bool `json:"paused"`
}

// DriveAccountMeta records which Google account the sync state belongs to, as the
// account's Drive permission ID. The engine resets the sync scope when a login
// reports a different account, because every stored Drive ID belongs to the old one.
type DriveAccountMeta struct {
	PermissionID string `json:"permissionId"`
	// CheckPending is set before a new login's token is saved and cleared once its
	// account is confirmed. While set, sync stays blocked, even across a restart,
	// so an interrupted login never leaves a token that is trusted unconfirmed.
	CheckPending bool `json:"checkPending,omitempty"`
}

// ClientIDMeta persists the per-vault client identifier. It is this client's
// identity in Drive stamps as well as in diagnostics, so ResetSyncScope keeps it:
// replacing it would make the client stop recognizing its own earlier uploads.
type ClientIDMeta struct {
	ID string `json:"id"`
}

// SessionMeta tracks initial-sync session state, chosen policy, and Full Scan progress.
type SessionMeta struct {
	State                    string `json:"state"` // SessionStatePending | SessionStateRunning | SessionStateDone
	Policy                   string `json:"policy,omitempty"`
	DeleteUnmatched          bool   `json:"deleteUnmatched,omitempty"`
	DeleteUnmatchedConfirmed bool   `json:"deleteUnmatchedConfirmed,omitempty"`
	StartedAtMs              int64  `json:"startedAtMs,omitempty"`
	ForcePrompt              bool   `json:"forcePrompt,omitempty"`
	// NextFolderID is where the round-robin cycle over Drive folder IDs resumes:
	// the folder after the last one scanned. Empty starts at the lowest ID.
	NextFolderID      string `json:"nextFolderId,omitempty"`
	LastCompletedAtMs int64  `json:"lastCompletedAtMs,omitempty"`
}

// DefaultSessionMeta returns the initial SessionMeta for a fresh DB or reset scope.
func DefaultSessionMeta(forcePrompt bool) SessionMeta {
	return SessionMeta{
		State:       SessionStatePending,
		ForcePrompt: forcePrompt,
	}
}

// RetryPathsMeta persists paths whose sync task failed in a prior session so
// the next Start() re-queues them rather than waiting for a periodic Full Scan.
type RetryPathsMeta struct {
	Paths []string `json:"paths,omitempty"`
}

// Snapshot holds all persisted rows loaded at startup from the 3 object stores.
type Snapshot struct {
	Files   []FileRecord
	Folders []FolderRecord
	Meta    map[string]json.RawMessage
}

// Store abstracts atomic persistence across the `files`, `folders`, and `meta` stores.
type Store interface {
	LoadAll(ctx context.Context) (*Snapshot, error)
	PutFile(ctx context.Context, rec FileRecord) error
	DeleteFile(ctx context.Context, path string) error
	MigrateFilePath(ctx context.Context, oldPath, newPath string, updated FileRecord) error
	PutFolders(ctx context.Context, folders []FolderRecord) error
	DeleteFolder(ctx context.Context, driveFolderID string) error
	PutMeta(ctx context.Context, key string, value any) error
	ResetSyncScope(ctx context.Context) error
	ClearAll(ctx context.Context) error
	Close() error
}

// NormalizeFileRecord recomputes DriveFileIDs as the sorted unique union of
// LastSynced.DriveFileID and every DriveVersions[i].FileID.
func NormalizeFileRecord(rec *FileRecord) {
	if rec == nil {
		return
	}
	seen := make(map[string]bool, len(rec.DriveVersions)+1)
	if rec.LastSynced != nil && strings.TrimSpace(rec.LastSynced.DriveFileID) != "" {
		seen[rec.LastSynced.DriveFileID] = true
	}
	for _, dv := range rec.DriveVersions {
		if strings.TrimSpace(dv.FileID) != "" {
			seen[dv.FileID] = true
		}
	}
	if len(seen) == 0 {
		rec.DriveFileIDs = nil
		return
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rec.DriveFileIDs = ids
}

func cloneFileRecord(rec FileRecord) FileRecord {
	out := rec
	if rec.LastSynced != nil {
		b := *rec.LastSynced
		b.Write = b.Write.Clone()
		out.LastSynced = &b
	}
	if rec.Local != nil {
		l := *rec.Local
		out.Local = &l
	}
	if rec.Conflict != nil {
		c := *rec.Conflict
		out.Conflict = &c
	}
	if rec.DriveVersions != nil {
		out.DriveVersions = slices.Clone(rec.DriveVersions)
		for i := range out.DriveVersions {
			out.DriveVersions[i].Write = out.DriveVersions[i].Write.Clone()
			out.DriveVersions[i].Trash = out.DriveVersions[i].Trash.Clone()
		}
	}
	if rec.DriveFileIDs != nil {
		out.DriveFileIDs = slices.Clone(rec.DriveFileIDs)
	}
	return out
}
