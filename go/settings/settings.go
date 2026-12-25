// Package settings defines VaultShare V2's canonical plugin configuration,
// normalization rules, and Go↔TypeScript RPC/UI data-transfer types.
//
// Structs defined here serve as the single source of truth for codegen in
// go/cmd/gents, which emits matching TypeScript interfaces and defaults into
// src/settings.generated.ts.
package settings

import (
	"slices"
	"strings"
)

// Conflict resolution strategy identifiers stored in PluginSettings.SyncResolution.
const (
	ResolutionMerge      = "merge"
	ResolutionKeepNewest = "keepNewest"
	ResolutionKeepOldest = "keepOldest"
	ResolutionKeepLocal  = "keepLocal"
	ResolutionKeepDrive  = "keepDrive"
	ResolutionManual     = "manual"
)

// Log severity levels ordered from most verbose to most critical.
const (
	LogDebug   = "DEBUG"
	LogInfo    = "INFO"
	LogWarning = "WARNING"
	LogError   = "ERROR"
)

// Concurrency, timer, and log buffer bounds.
const (
	SettingsSchemaVersion     = 1
	MinConcurrentWorkers      = 1
	MaxConcurrentWorkersLimit = 10
	// DriveRequestHeadroom is added to MaxConcurrentWorkers to cap concurrent
	// outbound Drive HTTP requests (covering systemWorker, presenceWorker, and
	// one probe or user-triggered RPC alongside file workers).
	DriveRequestHeadroom   = 3
	MinLogHorizon          = 50
	MaxLogHorizon          = 5000
	MaxMiddleResolutions   = 2
	MinOpenLockTimeoutSec  = 0
	// MaxOpenLockTimeoutSec caps OpenLockTimeoutSec (one minute).
	MaxOpenLockTimeoutSec  = 60
	MinQuitFlushTimeoutSec = 0
	// MaxQuitFlushTimeoutSec caps QuitFlushTimeoutSec (one minute).
	MaxQuitFlushTimeoutSec = 60
	MinFullScanIntervalMin = 5
	MaxFullScanIntervalMin = 10080
	MinPollIntervalSec     = 2
	MaxPollIntervalSec     = 3600
)

// Peer-tier identifiers stored in PresenceStatus.PeerMode.
const (
	PeerModeAlone   = "alone"
	PeerModePeer    = "peer"
	PeerModeOverlap = "overlap"
)

// PluginSettings holds all user-configurable VaultShare settings shared between
// the Obsidian TypeScript UI and the Go sync engine.
type PluginSettings struct {
	SchemaVersion       int      `json:"schemaVersion"`
	SyncRootFolder      string   `json:"syncRootFolder"`
	SyncResolution      []string `json:"syncResolution"`
	MinPollIntervalSec  int      `json:"minPollIntervalSec"`
	MaxPollIntervalSec  int      `json:"maxPollIntervalSec"`
	FullScanIntervalMin  int      `json:"fullScanIntervalMin"`
	MaxConcurrentWorkers int      `json:"maxConcurrentWorkers"`
	LogMinSeverity       string   `json:"logMinSeverity"`
	LogHorizon          int      `json:"logHorizon"`
	// OpenLockTimeoutSec bounds how long the active open file waits while a pending
	// Drive change reported by changes.list is fetched (data.json-only advanced override).
	// 0 means never make the user wait, so unlike positive-only durations 0 is a real
	// value, not "unset": a key missing from saved settings gets its default on the
	// TypeScript side, before Go sees it.
	OpenLockTimeoutSec int `json:"openLockTimeoutSec"`
	// QuitFlushTimeoutSec bounds how long Obsidian waits on quit to poll Drive,
	// save open files, and flush high-priority work (data.json-only advanced override).
	// 0 disables flushing on quit.
	QuitFlushTimeoutSec int `json:"quitFlushTimeoutSec"`
}

// DefaultSettings returns the canonical default settings for VaultShare V2.
func DefaultSettings() PluginSettings {
	return PluginSettings{
		SchemaVersion:       SettingsSchemaVersion,
		SyncRootFolder:      "",
		SyncResolution:      []string{ResolutionMerge, ResolutionKeepNewest, ResolutionManual},
		MinPollIntervalSec:  10,
		MaxPollIntervalSec:  60,
		FullScanIntervalMin:  1440,
		MaxConcurrentWorkers: 3,
		LogMinSeverity:       LogInfo,
		LogHorizon:          500,
		OpenLockTimeoutSec:  5,
		QuitFlushTimeoutSec: 5,
	}
}

func clampPositive(v, defVal, minVal, maxVal int) int {
	if v <= 0 {
		return defVal
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func clampNonNegative(v, defVal, maxVal int) int {
	if v < 0 {
		return defVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

// NormalizeSettings applies defaults, clamps numeric bounds, and enforces
// SyncResolution ordering invariants (Merge first if present, Manual always last).
func NormalizeSettings(cfg PluginSettings) PluginSettings {
	def := DefaultSettings()
	if cfg.SchemaVersion <= 0 {
		cfg.SchemaVersion = SettingsSchemaVersion
	}
	cfg.SyncRootFolder = strings.TrimSpace(cfg.SyncRootFolder)
	cfg.SyncResolution = NormalizeSyncResolution(cfg.SyncResolution)

	cfg.MinPollIntervalSec = clampPositive(cfg.MinPollIntervalSec, def.MinPollIntervalSec, MinPollIntervalSec, MaxPollIntervalSec)
	cfg.MaxPollIntervalSec = clampPositive(cfg.MaxPollIntervalSec, def.MaxPollIntervalSec, MinPollIntervalSec, MaxPollIntervalSec)
	if cfg.MaxPollIntervalSec < cfg.MinPollIntervalSec {
		cfg.MaxPollIntervalSec = cfg.MinPollIntervalSec
	}

	cfg.FullScanIntervalMin = clampPositive(cfg.FullScanIntervalMin, def.FullScanIntervalMin, MinFullScanIntervalMin, MaxFullScanIntervalMin)
	cfg.MaxConcurrentWorkers = clampPositive(cfg.MaxConcurrentWorkers, def.MaxConcurrentWorkers, MinConcurrentWorkers, MaxConcurrentWorkersLimit)

	switch cfg.LogMinSeverity {
	case LogDebug, LogInfo, LogWarning, LogError:
	default:
		cfg.LogMinSeverity = def.LogMinSeverity
	}

	cfg.OpenLockTimeoutSec = clampNonNegative(cfg.OpenLockTimeoutSec, def.OpenLockTimeoutSec, MaxOpenLockTimeoutSec)
	cfg.QuitFlushTimeoutSec = clampNonNegative(cfg.QuitFlushTimeoutSec, def.QuitFlushTimeoutSec, MaxQuitFlushTimeoutSec)
	cfg.LogHorizon = clampPositive(cfg.LogHorizon, def.LogHorizon, MinLogHorizon, MaxLogHorizon)

	return cfg
}

// MaxHTTPRequests returns the outbound Drive HTTP concurrency cap for cfg:
// clamped MaxConcurrentWorkers plus DriveRequestHeadroom.
func MaxHTTPRequests(cfg PluginSettings) int {
	workers := clampPositive(cfg.MaxConcurrentWorkers, DefaultSettings().MaxConcurrentWorkers, MinConcurrentWorkers, MaxConcurrentWorkersLimit)
	return workers + DriveRequestHeadroom
}

// NormalizeSyncResolution validates and canonicalizes a SyncResolution list:
// removes unknown/duplicate items, pins ResolutionMerge first if present, keeps
// at most MaxMiddleResolutions middle strategies, and always appends ResolutionManual.
func NormalizeSyncResolution(rules []string) []string {
	hasMerge := false
	middle := make([]string, 0, MaxMiddleResolutions)
	seen := make(map[string]bool)

	for _, r := range rules {
		switch r {
		case ResolutionMerge:
			hasMerge = true
		case ResolutionKeepNewest, ResolutionKeepOldest, ResolutionKeepLocal, ResolutionKeepDrive:
			if !seen[r] && len(middle) < MaxMiddleResolutions {
				seen[r] = true
				middle = append(middle, r)
			}
		case ResolutionManual:
			// Always pinned last below.
		}
	}

	if !hasMerge && len(middle) == 0 && len(rules) == 0 {
		return slices.Clone(DefaultSettings().SyncResolution)
	}

	out := make([]string, 0, 2+len(middle))
	if hasMerge {
		out = append(out, ResolutionMerge)
	}
	out = append(out, middle...)
	out = append(out, ResolutionManual)
	return out
}

// SanitizeDriveFolderName returns a Drive-safe folder name for syncRootFolder,
// falling back to "Vault" when empty.
func SanitizeDriveFolderName(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '-'
		default:
			if r < 32 {
				return -1
			}
			return r
		}
	}, strings.TrimSpace(name))
	cleaned = strings.Trim(cleaned, ". ")
	if cleaned == "" {
		return "Vault"
	}
	return cleaned
}

// ResolveSyncRootFolder returns the effective Drive sync root folder name,
// using the sanitized vault name when SyncRootFolder is empty.
func ResolveSyncRootFolder(vaultName, configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return SanitizeDriveFolderName(trimmed)
	}
	return SanitizeDriveFolderName(vaultName)
}

// InitialDeleteGuard describes >20 unmatched files held before trashing during initial sync.
type InitialDeleteGuard struct {
	Count int    `json:"count"`
	Side  string `json:"side"` // "local" | "drive"
}

// GlobalStatusEvent drives the compact status bar / mobile ribbon indicator.
type GlobalStatusEvent struct {
	Paused                bool                `json:"paused"`
	NeedsLogin            bool                `json:"needsLogin"`
	AwaitingInitialSync   bool                `json:"awaitingInitialSync"`
	PendingInitialDeletes *InitialDeleteGuard `json:"pendingInitialDeletes,omitempty"`
	ConflictsTotal        int                 `json:"conflictsTotal"`
	// PendingWork counts the files with event-driven Drive work pending: edits
	// in the local hold-down/dirty set, deletes awaiting rename matching, and
	// queued or running tasks that aren't Full Scan work. 0 means this device's
	// changes are on Drive and what its last poll found is applied.
	PendingWork int `json:"pendingWork"`
	// CatchingUp is true during the startup catch-up (local diff and first
	// Drive changes drain), which counts as pending work too. It is false while
	// sync is paused, signed out or offline, when the catch-up can't progress.
	CatchingUp bool `json:"catchingUp"`
	// FullScanActive is true while a Full Scan discovery pass is running.
	FullScanActive bool `json:"fullScanActive"`
}

// FullScanStatus summarizes the progress and throughput of the Full Scan walker.
type FullScanStatus struct {
	Active      bool    `json:"active"`
	Scanned     int     `json:"scanned"`
	Total       int     `json:"total"`
	FilesPerSec float64 `json:"filesPerSec"`
}

// CatchUpStatus times the startup catch-up of a session: the local changes diff
// plus the first changes.list drain, during which nothing else syncs.
type CatchUpStatus struct {
	// Running is true while the catch-up of the current session is in progress.
	Running bool `json:"running"`
	// LastMs is how long the most recent completed catch-up took.
	LastMs int64 `json:"lastMs"`
	// MaxMs is the longest catch-up this plugin session.
	MaxMs int64 `json:"maxMs"`
}

// QueueCounts reports currently queued tasks per priority lane.
type QueueCounts struct {
	High int `json:"high"`
	Bulk int `json:"bulk"`
}

// LatencyStats reports High-priority task latency in milliseconds (enqueue to completion).
type LatencyStats struct {
	EWMA float64 `json:"ewma"`
	Last float64 `json:"last"`
	Max  float64 `json:"max"`
}

// ResolutionCounters tracks sync outcomes executed during the current plugin session.
type ResolutionCounters struct {
	Merged        int `json:"merged"`
	KeptNewer     int `json:"keptNewer"`
	KeptOlder     int `json:"keptOlder"`
	KeptLocal     int `json:"keptLocal"`
	KeptDrive     int `json:"keptDrive"`
	Pushed        int `json:"pushed"`
	Pulled        int `json:"pulled"`
	Trashed       int `json:"trashed"`
	Renamed       int `json:"renamed"`
	ManualFlagged int `json:"manualFlagged"`
}

// ConflictCounts breaks down pending manual interventions by kind.
type ConflictCounts struct {
	Markers  int `json:"markers"`
	Versions int `json:"versions"`
	Missing  int `json:"missing"`
	Total    int `json:"total"`
}

// PresencePeerEntry describes one device entry observed in the sync root folder's
// appProperties presence table.
type PresencePeerEntry struct {
	ClientKey    string   `json:"clientKey"`
	IsSelf       bool     `json:"isSelf"`
	UpdatedAtSec int64    `json:"updatedAtSec"`
	AgeSec       int64    `json:"ageSec"`
	Fresh        bool     `json:"fresh"`
	Views        []string `json:"views"`
}

// PresenceStatus exposes both the client's local judgement of peer activity/cadence
// and the raw Drive presence table observed on the sync root folder.
type PresenceStatus struct {
	LocalActive        bool                `json:"localActive"`
	PeerMode           string              `json:"peerMode"`
	PollIntervalSec    int                 `json:"pollIntervalSec"`
	QuietDelaySec      int                 `json:"quietDelaySec"`
	StreamCapSec       int                 `json:"streamCapSec"`
	VisiblePaths       []string            `json:"visiblePaths"`
	RootVersion        int64               `json:"rootVersion"`
	SelfPresentOnDrive bool                `json:"selfPresentOnDrive"`
	Entries            []PresencePeerEntry `json:"entries"`
}

// FailingPathEntry describes a path experiencing repeated sync failures (B2.10).
type FailingPathEntry struct {
	Path          string `json:"path"`
	Attempts      int    `json:"attempts"`
	LastError     string `json:"lastError"`
	NextRetryAtMs int64  `json:"nextRetryAtMs,omitempty"`
}

// SyncStatusSnapshot is the full telemetry payload polled by SyncStatusView while open.
type SyncStatusSnapshot struct {
	Paused                bool                `json:"paused"`
	NeedsLogin            bool                `json:"needsLogin"`
	AwaitingInitialSync   bool                `json:"awaitingInitialSync"`
	PendingInitialDeletes *InitialDeleteGuard `json:"pendingInitialDeletes,omitempty"`
	AccountCheckPending   bool                `json:"accountCheckPending"`
	FullScan              FullScanStatus      `json:"fullScan"`
	Queued                QueueCounts         `json:"queued"`
	InFlight              int                 `json:"inFlight"`
	HighPriLatencyMs      LatencyStats        `json:"highPriLatencyMs"`
	StartupCatchUp        CatchUpStatus       `json:"startupCatchUp"`
	SessionResolutions    ResolutionCounters  `json:"sessionResolutions"`
	Conflicts             ConflictCounts      `json:"conflicts"`
	Presence              PresenceStatus      `json:"presence"`
	FailingPaths          []FailingPathEntry  `json:"failingPaths"`
}

// LogEntry represents a single structured log record retained in Go's ring buffer.
type LogEntry struct {
	TimestampMs int64  `json:"timestampMs"`
	Severity    string `json:"severity"`
	Message     string `json:"message"`
	Detail      string `json:"detail,omitempty"`
}

// ConflictCandidate describes one competing version surfaced in ReconcileView.
type ConflictCandidate struct {
	Source       string `json:"source"` // "local" | "drive"
	FileID       string `json:"fileId,omitempty"`
	Name         string `json:"name"`
	MimeType     string `json:"mimeType"`
	ModifiedTime string `json:"modifiedTime"`
	Size         int64  `json:"size"`
	Trashed      bool   `json:"trashed,omitempty"`
	MD5          string `json:"md5,omitempty"`
}

// ConflictItem describes a file flagged for manual resolution in the Sync State DB.
type ConflictItem struct {
	Path         string              `json:"path"`
	Kind         string              `json:"kind"` // "markers" | "versions" | "missing"
	Summary      string              `json:"summary"`
	DetectedAtMs int64               `json:"detectedAtMs"`
	Candidates   []ConflictCandidate `json:"candidates"`
	// Mergeable reports whether the "merge" choice applies: a text file in a
	// versions or missing conflict with a live Drive copy and at least two live
	// versions in all.
	Mergeable bool `json:"mergeable"`
}

// VaultEventPayload carries local Obsidian Vault mutation events into Go.
type VaultEventPayload struct {
	Kind     string `json:"kind"` // "create" | "modify" | "delete" | "rename"
	Path     string `json:"path"`
	OldPath  string `json:"oldPath,omitempty"`
	IsFolder bool   `json:"isFolder,omitempty"`
	Size     int64  `json:"size,omitempty"`
	MTimeMs  int64  `json:"mtimeMs,omitempty"`
}

// SetRefreshTokenRequest passes an OAuth refresh token obtained via callback to Go.
type SetRefreshTokenRequest struct {
	Token string `json:"token"`
}

// FlushResult reports whether all High-priority sync tasks drained cleanly
// and, for flushPending({poll: true}), how its Drive check went.
type FlushResult struct {
	Drained bool `json:"drained"`
	// DriveCheck is the flush's changes.list poll: DriveCheckDone,
	// DriveCheckFailed (Drive unreachable), DriveCheckDeferred (a Full Scan was
	// running; the poll runs after it), or "" when there was none.
	DriveCheck string `json:"driveCheck"`
}

// FlushResult.DriveCheck values.
const (
	DriveCheckDone     = "done"
	DriveCheckFailed   = "failed"
	DriveCheckDeferred = "deferred"
)

// SetLogStreamRequest toggles live logEntry event emission when LogView opens/closes.
type SetLogStreamRequest struct {
	Enabled bool `json:"enabled"`
}

// SetOpenPathsRequest reports the files open in a view and the active file
// ("" if none). Open files with a pending Drive change run in the interactive
// lane, with the active file popped first and early-locked during its fetch.
type SetOpenPathsRequest struct {
	Paths  []string `json:"paths"`
	Active string   `json:"active"`
}

// TriggerEventSyncRequest flushes dirty local edits and requests a coalesced Drive changes poll.
type TriggerEventSyncRequest struct {
	Reason string `json:"reason"` // "open" | "focus" | "online"
	Path   string `json:"path,omitempty"`
}

// FlushPendingRequest drains local edits and high-priority sync tasks, optionally polling Drive first.
type FlushPendingRequest struct {
	Poll      bool `json:"poll"`
	TimeoutMs int  `json:"timeoutMs,omitempty"`
}

// InitialSyncSummary reports qualitative local and Drive population for the Initial Sync modal.
type InitialSyncSummary struct {
	LocalStatus string `json:"localStatus"` // "empty" | "populated"
	DriveStatus string `json:"driveStatus"` // "scanning" | "notCreated" | "empty" | "populated"
}

// ConfirmInitialSyncRequest submits the user's chosen policy for a new sync session.
type ConfirmInitialSyncRequest struct {
	Policy          string `json:"policy"` // "merge" | "preferDrive" | "preferLocal"
	DeleteUnmatched bool   `json:"deleteUnmatched"`
}

// ResolveInitialDeleteGuardRequest confirms or cancels >20 unmatched initial deletions.
type ResolveInitialDeleteGuardRequest struct {
	ConfirmDelete bool `json:"confirmDelete"`
}

// SetVisibleRequest reports whether the Obsidian window is visible; while it is
// hidden no timer polls run. LongAbsence asks ReturnToForeground to also run a
// local stat diff and close the drain gate before polling.
type SetVisibleRequest struct {
	Visible     bool `json:"visible"`
	LongAbsence bool `json:"longAbsence,omitempty"`
}

// SetUserActiveRequest reports whether the user is actively interacting with Obsidian.
type SetUserActiveRequest struct {
	Active bool `json:"active"`
}

// GetLogsRequest optionally filters the returned ring-buffer entries by severity.
type GetLogsRequest struct {
	MinSeverity string `json:"minSeverity,omitempty"`
}

// GetConflictContentRequest identifies a conflict candidate to preview in ReconcileView.
type GetConflictContentRequest struct {
	Path   string `json:"path"`
	Source string `json:"source"` // "local" | "drive"
	FileID string `json:"fileId,omitempty"`
}

// GetConflictContentResult returns text or binary metadata for conflict preview.
type GetConflictContentResult struct {
	Text     string `json:"text,omitempty"`
	IsBinary bool   `json:"isBinary"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
}

// ResolveVersionConflictRequest selects the winning version for a versions/missing conflict.
type ResolveVersionConflictRequest struct {
	Path        string `json:"path"`
	Winner      string `json:"winner"` // "local" | "drive" | "merge" | "delete"
	DriveFileID string `json:"driveFileId,omitempty"`
}

// PathRequest addresses a single vault-relative file path.
type PathRequest struct {
	Path string `json:"path"`
}
