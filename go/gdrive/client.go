package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vaultshare/go/syncstate"
)

const (
	defaultDriveAPIBase   = "https://www.googleapis.com/drive/v3"
	defaultDriveUploadAPI = "https://www.googleapis.com/upload/drive/v3"
	// FolderMimeType is Google Drive's MIME type for folder resources.
	FolderMimeType     = "application/vnd.google-apps.folder"
	googleAppsPrefix   = "application/vnd.google-apps."
	vaultShareRootName = "VaultShare"
	fileFields         = "id,name,mimeType,parents,trashed,explicitlyTrashed,modifiedTime,size,md5Checksum,sha256Checksum,headRevisionId,version,appProperties"
)

// ErrAlreadyExists is returned by CreateFile when a file with the same name
// already exists inside the target parent folder.
var ErrAlreadyExists = errors.New("gdrive: file already exists in parent folder")

// RetryOptions configures exponential backoff retries for transient Drive API errors.
type RetryOptions struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	Sleep       func(ctx context.Context, d time.Duration) error
	Jitter      func(base time.Duration) time.Duration
}

// DefaultRetryOptions returns production backoff defaults (~0.5s doubling up to 30s across 6 attempts).
func DefaultRetryOptions() RetryOptions {
	return RetryOptions{
		MaxAttempts: 6,
		BaseDelay:   500 * time.Millisecond,
		MaxDelay:    30 * time.Second,
		Sleep:       sleepContext,
		Jitter: func(base time.Duration) time.Duration {
			if base <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(int64(base)))
		},
	}
}

// APIError represents a non-2xx response returned by Google Drive v3.
type APIError struct {
	StatusCode int
	Message    string
}

// Error returns the error message, implementing the error interface.
func (e *APIError) Error() string {
	return e.Message
}

// IsNotFound reports whether err is a Drive 404: the file was permanently
// deleted, or the signed-in account can't see it.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// DriveFile represents a Google Drive v3 File resource projected for sync.
type DriveFile struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	MimeType       string   `json:"mimeType"`
	Parents        []string `json:"parents"`
	Trashed        bool     `json:"trashed"`
	ModifiedTime   string   `json:"modifiedTime"`
	Size           string   `json:"size"`
	MD5Checksum    string   `json:"md5Checksum"`
	SHA256Checksum string   `json:"sha256Checksum"`
	HeadRevisionID string `json:"headRevisionId"`
	// Version is Drive's monotonically increasing resource version (returned as a
	// stringified integer by the API).
	Version int64 `json:"version,string,omitempty"`
	// AppProperties holds the raw appProperties map returned by Drive, private
	// to this app's OAuth client.
	AppProperties map[string]string `json:"appProperties,omitempty"`
	// ExplicitlyTrashed is true when the file itself was trashed, false when it
	// only inherits Trashed from a parent folder.
	ExplicitlyTrashed bool `json:"explicitlyTrashed"`
	// Write and Trash are the stamps parsed from the file's appProperties (see
	// stamp.go); nil when the keys are absent. gdrive only carries them;
	// syncengine interprets them.
	Write *syncstate.Stamp `json:"-"`
	Trash *syncstate.Stamp `json:"-"`
}

// UnmarshalJSON decodes a Drive file resource, preserves raw AppProperties,
// parses string or numeric version values, and extracts stamps out of
// appProperties, ignoring keys it doesn't know.
func (f *DriveFile) UnmarshalJSON(data []byte) error {
	type plain DriveFile // same fields, without this method
	var raw struct {
		plain
		RawVersion json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*f = DriveFile(raw.plain)
	if vStr := strings.Trim(strings.TrimSpace(string(raw.RawVersion)), `"`); vStr != "" && vStr != "null" {
		if v, err := strconv.ParseInt(vStr, 10, 64); err == nil {
			f.Version = v
		}
	}
	f.Write, f.Trash = parseStamps(f.AppProperties)
	return nil
}

// ByteSize parses Drive's string-encoded byte size into int64.
func (f DriveFile) ByteSize() int64 {
	sz, _ := strconv.ParseInt(strings.TrimSpace(f.Size), 10, 64)
	return sz
}

// FirstParent returns the primary parent folder ID, or empty string if absent.
func (f DriveFile) FirstParent() string {
	if len(f.Parents) == 0 {
		return ""
	}
	return f.Parents[0]
}

// IsGoogleNativeDoc reports whether mimeType is a non-folder Google Workspace native document.
func IsGoogleNativeDoc(mimeType string) bool {
	return strings.HasPrefix(mimeType, googleAppsPrefix) && mimeType != FolderMimeType
}

// SyncRootIDs identifies the resolved VaultShare container and vault sync root folders.
type SyncRootIDs struct {
	VaultShareFolderID string
	RootFolderID       string
}

// ChangeItem represents a single entry returned by Google Drive changes.list.
type ChangeItem struct {
	FileID  string     `json:"fileId"`
	Removed bool       `json:"removed"`
	File    *DriveFile `json:"file"`
}

// ChangePage holds all changes gathered across one changes.list poll cycle.
type ChangePage struct {
	Changes []ChangeItem
	// NextPageToken is set when more pages follow; pass it to the next ListChanges.
	NextPageToken string
	// NewStartPageToken is set on the last page: the token to persist once the
	// whole drain has been applied.
	NewStartPageToken string
}

type createKey struct {
	parentID string
	name     string
}

// Client calls the Google Drive v3 REST API over a semaphore-capped *http.Client.
type Client struct {
	httpClient *http.Client
	auth       *TokenManager
	apiBase    string
	uploadBase string
	retry      RetryOptions

	chunkSize int // configurable for tests; defaults to 4 MiB

	serverClockOffsetNs atomic.Int64
	now                 func() time.Time // optional test clock; defaults to time.Now

	createMu    sync.Mutex
	createLocks map[createKey]chan struct{}
}

// NewClient constructs a Drive v3 Client with the provided HTTP client and TokenManager.
func NewClient(httpClient *http.Client, auth *TokenManager, retry RetryOptions) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	def := DefaultRetryOptions()
	if retry.MaxAttempts <= 0 {
		retry.MaxAttempts = def.MaxAttempts
	}
	if retry.BaseDelay <= 0 {
		retry.BaseDelay = def.BaseDelay
	}
	if retry.MaxDelay <= 0 {
		retry.MaxDelay = def.MaxDelay
	}
	if retry.Sleep == nil {
		retry.Sleep = def.Sleep
	}
	if retry.Jitter == nil {
		retry.Jitter = def.Jitter
	}
	return &Client{
		httpClient:  httpClient,
		auth:        auth,
		apiBase:     defaultDriveAPIBase,
		uploadBase:  defaultDriveUploadAPI,
		retry:       retry,
		chunkSize:   defaultResumableChunkSize,
		createLocks: make(map[createKey]chan struct{}),
	}
}

// SetEndpoints overrides the Drive API and upload base URLs (used in tests).
func (c *Client) SetEndpoints(apiBase, uploadBase string) {
	c.apiBase = strings.TrimRight(apiBase, "/")
	c.uploadBase = strings.TrimRight(uploadBase, "/")
}

func (c *Client) nowFunc() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) recordServerDate(headers http.Header) {
	if headers == nil {
		return
	}
	raw := strings.TrimSpace(headers.Get("Date"))
	if raw == "" {
		return
	}
	serverTime, err := http.ParseTime(raw)
	if err != nil {
		return
	}
	c.serverClockOffsetNs.Store(int64(serverTime.Sub(c.nowFunc())))
}

// ServerClockOffset returns the last observed Drive server-minus-local clock offset
// derived from HTTP Date response headers (0 before any response with a valid Date).
func (c *Client) ServerClockOffset() time.Duration {
	return time.Duration(c.serverClockOffsetNs.Load())
}

// ServerNow returns the current time adjusted by ServerClockOffset.
func (c *Client) ServerNow() time.Time {
	return c.nowFunc().Add(c.ServerClockOffset())
}

// lockCreate acquires a context-aware single-flight lock for (parentID, name)
// without holding any sync.Mutex across network I/O, and evicts the map entry
// when released so createLocks never grows unbounded.
func (c *Client) lockCreate(ctx context.Context, parentID, name string) (func(), error) {
	key := createKey{parentID: parentID, name: name}
	for {
		c.createMu.Lock()
		waitCh, busy := c.createLocks[key]
		if !busy {
			done := make(chan struct{})
			c.createLocks[key] = done
			c.createMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					c.createMu.Lock()
					delete(c.createLocks, key)
					close(done)
					c.createMu.Unlock()
				})
			}, nil
		}
		c.createMu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-waitCh:
		}
	}
}

type driveFileListResponse struct {
	Files         []DriveFile `json:"files"`
	NextPageToken string      `json:"nextPageToken"`
}

// FindSyncRoot performs a read-only lookup of `My Drive / VaultShare / <syncRootFolder>`
// without creating any folder. It returns (ids, false, nil) when either segment is absent.
func (c *Client) FindSyncRoot(ctx context.Context, syncRootFolder string) (SyncRootIDs, bool, error) {
	if err := requireNonBlank("syncRootFolder", syncRootFolder); err != nil {
		return SyncRootIDs{}, false, err
	}
	vsMatches, err := c.findChildren(ctx, "root", vaultShareRootName, true)
	if err != nil {
		return SyncRootIDs{}, false, fmt.Errorf("find VaultShare root: %w", err)
	}
	if len(vsMatches) == 0 {
		return SyncRootIDs{}, false, nil
	}
	vsID := pickCanonicalFolder(vsMatches)

	rootMatches, err := c.findChildren(ctx, vsID.ID, syncRootFolder, true)
	if err != nil {
		return SyncRootIDs{}, false, fmt.Errorf("find sync root %q: %w", syncRootFolder, err)
	}
	if len(rootMatches) == 0 {
		return SyncRootIDs{}, false, nil
	}
	rootID := pickCanonicalFolder(rootMatches)
	return SyncRootIDs{
		VaultShareFolderID: vsID.ID,
		RootFolderID:       rootID.ID,
	}, true, nil
}

// EnsureSyncRoot resolves or creates `My Drive / VaultShare / <syncRootFolder>`.
func (c *Client) EnsureSyncRoot(ctx context.Context, syncRootFolder string) (SyncRootIDs, error) {
	if err := requireNonBlank("syncRootFolder", syncRootFolder); err != nil {
		return SyncRootIDs{}, err
	}
	vsID, err := c.ensureSingleFolder(ctx, "root", vaultShareRootName)
	if err != nil {
		return SyncRootIDs{}, fmt.Errorf("ensure VaultShare root: %w", err)
	}
	rootID, err := c.ensureSingleFolder(ctx, vsID.ID, syncRootFolder)
	if err != nil {
		return SyncRootIDs{}, fmt.Errorf("ensure sync root %q: %w", syncRootFolder, err)
	}
	return SyncRootIDs{
		VaultShareFolderID: vsID.ID,
		RootFolderID:       rootID.ID,
	}, nil
}

// EnsureFolderPath resolves or creates every segment of relDir recursively under rootID,
// returning the leaf folder ID and any newly discovered/created FolderRecords.
func (c *Client) EnsureFolderPath(ctx context.Context, rootID, relDir string) (string, []syncstate.FolderRecord, error) {
	if err := requireNonBlank("rootID", rootID); err != nil {
		return "", nil, err
	}
	segments, err := splitFolderPath(relDir)
	if err != nil {
		return "", nil, err
	}
	if len(segments) == 0 {
		return rootID, nil, nil
	}

	parentID := rootID
	var curPath string
	var records []syncstate.FolderRecord

	for _, seg := range segments {
		if curPath == "" {
			curPath = seg
		} else {
			curPath = curPath + "/" + seg
		}
		folder, err := c.ensureSingleFolder(ctx, parentID, seg)
		if err != nil {
			return "", records, err
		}
		records = append(records, syncstate.FolderRecord{
			DriveFolderID: folder.ID,
			ParentID:      parentID,
			Name:          seg,
			Path:          curPath,
			ModifiedTime:  folder.ModifiedTime,
		})
		parentID = folder.ID
	}
	return parentID, records, nil
}

func (c *Client) ensureSingleFolder(ctx context.Context, parentID, name string) (DriveFile, error) {
	if err := requireNonBlank("parentID", parentID); err != nil {
		return DriveFile{}, err
	}
	if err := requireNonBlank("name", name); err != nil {
		return DriveFile{}, err
	}
	unlock, err := c.lockCreate(ctx, parentID, name)
	if err != nil {
		return DriveFile{}, err
	}
	defer unlock()

	matches, err := c.findChildren(ctx, parentID, name, true)
	if err != nil {
		return DriveFile{}, err
	}
	if len(matches) > 0 {
		return pickCanonicalFolder(matches), nil
	}
	return c.createFolder(ctx, parentID, name)
}

// pickCanonicalFolder chooses among same-named folders by the smallest ID (plain
// string compare). Every client makes the same choice without looking at
// timestamps; the smallest ID is not necessarily the oldest folder.
func pickCanonicalFolder(folders []DriveFile) DriveFile {
	return slices.MinFunc(folders, func(a, b DriveFile) int { return strings.Compare(a.ID, b.ID) })
}

// ListChildren returns all non-trashed subfolders and regular files directly inside folderID.
func (c *Client) ListChildren(ctx context.Context, folderID string) (folders []DriveFile, files []DriveFile, err error) {
	if err := requireNonBlank("folderID", folderID); err != nil {
		return nil, nil, err
	}
	q := fmt.Sprintf("'%s' in parents and trashed=false", escapeQueryLiteral(folderID))
	fields := "nextPageToken,files(" + fileFields + ")"
	baseURL := fmt.Sprintf(
		"%s/files?q=%s&fields=%s&pageSize=1000",
		c.apiBase,
		url.QueryEscape(q),
		url.QueryEscape(fields),
	)

	pageToken := ""
	for {
		reqURL := baseURL
		if pageToken != "" {
			reqURL += "&pageToken=" + url.QueryEscape(pageToken)
		}
		status, body, reqErr := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
		if reqErr != nil {
			return nil, nil, reqErr
		}
		if err := checkStatus(status, body); err != nil {
			return nil, nil, err
		}
		var page driveFileListResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, nil, fmt.Errorf("parse Drive child list: %w", err)
		}
		for _, item := range page.Files {
			if item.MimeType == FolderMimeType {
				folders = append(folders, item)
			} else if !IsGoogleNativeDoc(item.MimeType) {
				files = append(files, item)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return folders, files, nil
}

// FindInParents queries all supplied parent folder IDs for non-trashed files named name.
func (c *Client) FindInParents(ctx context.Context, parentIDs []string, name string) ([]DriveFile, error) {
	if err := requireNonBlank("name", name); err != nil {
		return nil, err
	}
	for _, pid := range parentIDs {
		if err := requireNonBlank("parentID", pid); err != nil {
			return nil, err
		}
	}
	if len(parentIDs) == 0 {
		return nil, nil
	}
	var all []DriveFile
	seen := make(map[string]bool)
	for _, pid := range parentIDs {
		matches, err := c.findChildren(ctx, pid, name, false)
		if err != nil {
			return nil, err
		}
		for _, f := range matches {
			if !seen[f.ID] && !IsGoogleNativeDoc(f.MimeType) {
				seen[f.ID] = true
				all = append(all, f)
			}
		}
	}
	return all, nil
}

func (c *Client) findChildren(ctx context.Context, parentID, name string, wantFolder bool) ([]DriveFile, error) {
	mimeClause := "mimeType!='" + FolderMimeType + "'"
	if wantFolder {
		mimeClause = "mimeType='" + FolderMimeType + "'"
	}
	q := fmt.Sprintf("'%s' in parents and name='%s' and %s and trashed=false", escapeQueryLiteral(parentID), escapeQueryLiteral(name), mimeClause)
	baseURL := fmt.Sprintf(
		"%s/files?q=%s&fields=%s&pageSize=1000",
		c.apiBase,
		url.QueryEscape(q),
		url.QueryEscape("nextPageToken,files("+fileFields+")"),
	)

	var out []DriveFile
	pageToken := ""
	for {
		reqURL := baseURL
		if pageToken != "" {
			reqURL += "&pageToken=" + url.QueryEscape(pageToken)
		}
		status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := checkStatus(status, body); err != nil {
			return nil, err
		}
		var page driveFileListResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse Drive child search: %w", err)
		}
		out = append(out, page.Files...)
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return out, nil
}

// GetFileMeta fetches metadata for fileID, returning found=false on 404.
func (c *Client) GetFileMeta(ctx context.Context, fileID string) (DriveFile, bool, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return DriveFile{}, false, err
	}
	reqURL := fmt.Sprintf("%s/files/%s?fields=%s", c.apiBase, url.PathEscape(fileID), url.QueryEscape(fileFields))
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return DriveFile{}, false, err
	}
	if status == http.StatusNotFound {
		return DriveFile{}, false, nil
	}
	if err := checkStatus(status, body); err != nil {
		return DriveFile{}, false, err
	}
	var meta DriveFile
	if err := json.Unmarshal(body, &meta); err != nil {
		return DriveFile{}, false, fmt.Errorf("parse Drive file metadata: %w", err)
	}
	return meta, true, nil
}

// DownloadFile downloads the raw binary content of fileID.
func (c *Client) DownloadFile(ctx context.Context, fileID string) ([]byte, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return nil, err
	}
	reqURL := fmt.Sprintf("%s/files/%s?alt=media", c.apiBase, url.PathEscape(fileID))
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(status, body); err != nil {
		return nil, err
	}
	return body, nil
}

// DownloadRevision downloads an earlier Drive file revision for 3-way merge base reconstruction.
// Returns (nil, false, nil) when Drive has pruned the revision (HTTP 404), and
// likewise for 403 downloadRestrictedForRevision: Google's guide says only Keep
// Forever revisions can be downloaded, which live test V1 found unenforced, so
// this is only a guard in case Drive starts enforcing it.
func (c *Client) DownloadRevision(ctx context.Context, fileID, revisionID string) ([]byte, bool, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(revisionID) == "" {
		return nil, false, nil
	}
	reqURL := fmt.Sprintf("%s/files/%s/revisions/%s?alt=media", c.apiBase, url.PathEscape(fileID), url.PathEscape(revisionID))
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound || (status == http.StatusForbidden && hasErrorReason(body, "downloadRestrictedForRevision")) {
		return nil, false, nil
	}
	if err := checkStatus(status, body); err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// MoveRenameFile moves fileID from oldParentID to newParentID (when distinct) and updates its name.
func (c *Client) MoveRenameFile(ctx context.Context, fileID, newParentID, oldParentID, newName string) (DriveFile, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return DriveFile{}, err
	}
	if newName == "" {
		return DriveFile{}, errors.New("gdrive: empty newName")
	}
	q := url.Values{}
	q.Set("fields", fileFields)
	if newParentID != "" {
		if oldParentID == "" {
			meta, found, err := c.GetFileMeta(ctx, fileID)
			if err != nil {
				return DriveFile{}, err
			}
			if !found {
				return DriveFile{}, &APIError{
					StatusCode: http.StatusNotFound,
					Message:    fmt.Sprintf("Drive file not found: %s", fileID),
				}
			}
			var remove []string
			seen := make(map[string]bool, len(meta.Parents))
			for _, p := range meta.Parents {
				if p != "" && p != newParentID && !seen[p] {
					seen[p] = true
					remove = append(remove, p)
				}
			}
			if len(remove) > 0 {
				q.Set("removeParents", strings.Join(remove, ","))
			}
			if !slices.Contains(meta.Parents, newParentID) {
				q.Set("addParents", newParentID)
			}
		} else if newParentID != oldParentID {
			q.Set("addParents", newParentID)
			q.Set("removeParents", oldParentID)
		}
	}
	bodyMap := map[string]string{"name": newName}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return DriveFile{}, err
	}
	reqURL := fmt.Sprintf("%s/files/%s?%s", c.apiBase, url.PathEscape(fileID), q.Encode())
	status, respBody, err := c.doAuthenticated(ctx, http.MethodPatch, reqURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return DriveFile{}, err
	}
	if err := checkStatus(status, respBody); err != nil {
		return DriveFile{}, err
	}
	var updated DriveFile
	if err := json.Unmarshal(respBody, &updated); err != nil {
		return DriveFile{}, fmt.Errorf("parse moved Drive file: %w", err)
	}
	return updated, nil
}

// TrashFile moves fileID to Google Drive Trash (`trashed: true`) and, in the
// same request, writes the trash stamp (appProperties vst, vstb).
func (c *Client) TrashFile(ctx context.Context, fileID string, stamp syncstate.Stamp) error {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return err
	}
	props, err := trashStampProps(stamp)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"trashed": true, "appProperties": props})
	if err != nil {
		return err
	}
	reqURL := fmt.Sprintf("%s/files/%s?fields=%s", c.apiBase, url.PathEscape(fileID), url.QueryEscape("id,trashed"))
	status, respBody, err := c.doAuthenticated(ctx, http.MethodPatch, reqURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return err
	}
	return checkStatus(status, respBody)
}

// UntrashFile restores fileID from the Drive trash (files.update with
// trashed=false, as Google documents for recovering a file) and returns its
// refreshed metadata. Google doesn't document what happens to a file that is
// trashed only because a parent folder is, so callers must check the returned
// Trashed flag and the file's location rather than assume it is live.
//
// The same request clears the trash stamp, so a restored file carries none.
func (c *Client) UntrashFile(ctx context.Context, fileID string) (DriveFile, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return DriveFile{}, err
	}
	payload, err := json.Marshal(map[string]any{"trashed": false, "appProperties": clearTrashStampProps()})
	if err != nil {
		return DriveFile{}, err
	}
	reqURL := fmt.Sprintf("%s/files/%s?fields=%s", c.apiBase, url.PathEscape(fileID), url.QueryEscape(fileFields))
	status, body, err := c.doAuthenticated(ctx, http.MethodPatch, reqURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return DriveFile{}, err
	}
	if err := checkStatus(status, body); err != nil {
		return DriveFile{}, err
	}
	var meta DriveFile
	if err := json.Unmarshal(body, &meta); err != nil {
		return DriveFile{}, fmt.Errorf("parse untrashed Drive file metadata: %w", err)
	}
	return meta, nil
}

// PatchAppProperties sends a metadata-only PATCH updating appProperties on
// fileID. A nil value serializes as JSON null, deleting that key without
// clobbering sibling keys. Validates key+value UTF-8 byte limits pre-flight.
func (c *Client) PatchAppProperties(ctx context.Context, fileID string, props map[string]*string) (DriveFile, error) {
	if strings.TrimSpace(fileID) == "" {
		return DriveFile{}, fmt.Errorf("%w: empty fileID", ErrInvalidAppProperty)
	}
	if err := ValidateAppProperties(props); err != nil {
		return DriveFile{}, err
	}
	payload, err := json.Marshal(map[string]any{"appProperties": props})
	if err != nil {
		return DriveFile{}, err
	}
	reqURL := fmt.Sprintf("%s/files/%s?fields=%s", c.apiBase, url.PathEscape(fileID), url.QueryEscape(fileFields))
	status, respBody, err := c.doAuthenticated(ctx, http.MethodPatch, reqURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return DriveFile{}, err
	}
	if err := checkStatus(status, respBody); err != nil {
		return DriveFile{}, err
	}
	var updated DriveFile
	if err := json.Unmarshal(respBody, &updated); err != nil {
		return DriveFile{}, fmt.Errorf("parse patched Drive file metadata: %w", err)
	}
	return updated, nil
}

type aboutUserResp struct {
	User struct {
		PermissionID string `json:"permissionId"`
	} `json:"user"`
}

// AccountID returns the signed-in Google account's Drive permission ID
// (about.get with fields=user(permissionId); the fields parameter is required).
// It is stable per account, so the engine uses it to detect a login with a
// different account.
func (c *Client) AccountID(ctx context.Context) (string, error) {
	reqURL := fmt.Sprintf("%s/about?fields=%s", c.apiBase, url.QueryEscape("user(permissionId)"))
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return "", err
	}
	if err := checkStatus(status, body); err != nil {
		return "", err
	}
	var parsed aboutUserResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("parse about.get response: %w", err)
	}
	if parsed.User.PermissionID == "" {
		return "", errors.New("gdrive: about.get returned no user permissionId")
	}
	return parsed.User.PermissionID, nil
}

type startPageTokenResp struct {
	StartPageToken string `json:"startPageToken"`
}

// GetStartPageToken fetches the current Drive changes cursor.
func (c *Client) GetStartPageToken(ctx context.Context) (string, error) {
	reqURL := fmt.Sprintf("%s/changes/startPageToken", c.apiBase)
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return "", err
	}
	if err := checkStatus(status, body); err != nil {
		return "", err
	}
	var parsed startPageTokenResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("parse startPageToken: %w", err)
	}
	return parsed.StartPageToken, nil
}

type driveChangesResponse struct {
	NextPageToken     string       `json:"nextPageToken"`
	NewStartPageToken string       `json:"newStartPageToken"`
	Changes           []ChangeItem `json:"changes"`
}

// ListChanges fetches one page of Drive changes starting at pageToken. The
// caller follows NextPageToken until a page carries NewStartPageToken, so each
// page can be applied as it arrives.
func (c *Client) ListChanges(ctx context.Context, pageToken string) (ChangePage, error) {
	q := url.Values{}
	q.Set("pageToken", pageToken)
	q.Set("includeRemoved", "true")
	q.Set("spaces", "drive")
	q.Set("pageSize", "1000")
	q.Set("fields", "nextPageToken,newStartPageToken,changes(fileId,removed,file("+fileFields+"))")

	reqURL := fmt.Sprintf("%s/changes?%s", c.apiBase, q.Encode())
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return ChangePage{}, err
	}
	if err := checkStatus(status, body); err != nil {
		return ChangePage{}, err
	}
	var page driveChangesResponse
	if err := json.Unmarshal(body, &page); err != nil {
		return ChangePage{}, fmt.Errorf("parse changes.list: %w", err)
	}
	return ChangePage{Changes: page.Changes, NextPageToken: page.NextPageToken, NewStartPageToken: page.NewStartPageToken}, nil
}

func (c *Client) createFolder(ctx context.Context, parentID, name string) (DriveFile, error) {
	if err := requireNonBlank("parentID", parentID); err != nil {
		return DriveFile{}, err
	}
	if err := requireNonBlank("name", name); err != nil {
		return DriveFile{}, err
	}
	generatedID, err := c.generateFileID(ctx)
	if err != nil {
		return DriveFile{}, err
	}
	payload, err := json.Marshal(map[string]any{
		"id":       generatedID,
		"name":     name,
		"mimeType": FolderMimeType,
		"parents":  []string{parentID},
	})
	if err != nil {
		return DriveFile{}, err
	}
	reqURL := fmt.Sprintf("%s/files?fields=%s", c.apiBase, url.QueryEscape(fileFields))
	status, body, err := c.doAuthenticated(ctx, http.MethodPost, reqURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return DriveFile{}, err
	}
	if status == http.StatusConflict {
		got, found, getErr := c.GetFileMeta(ctx, generatedID)
		if getErr == nil && found && !got.Trashed && got.MimeType == FolderMimeType && got.Name == name {
			return got, nil
		}
	}
	if err := checkStatus(status, body); err != nil {
		return DriveFile{}, err
	}
	var folder DriveFile
	if err := json.Unmarshal(body, &folder); err != nil {
		return DriveFile{}, fmt.Errorf("parse created Drive folder: %w", err)
	}
	return folder, nil
}

func (c *Client) doAuthenticated(
	ctx context.Context,
	method string,
	reqURL string,
	extraHeaders map[string]string,
	body []byte,
) (int, []byte, error) {
	status, respBody, err := c.requestWithRetry(ctx, method, reqURL, extraHeaders, body, true)
	if err == nil && status == http.StatusUnauthorized {
		c.auth.Invalidate()
		return c.requestWithRetry(ctx, method, reqURL, extraHeaders, body, true)
	}
	return status, respBody, err
}

func (c *Client) requestWithRetry(
	ctx context.Context,
	method string,
	reqURL string,
	extraHeaders map[string]string,
	body []byte,
	withAuth bool,
) (int, []byte, error) {
	var lastErr error
	for attempt := 1; attempt <= c.retry.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}

		var token string
		if withAuth {
			var err error
			token, err = c.auth.AccessToken(ctx)
			if err != nil {
				return 0, nil, err
			}
		}

		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
		if err != nil {
			return 0, nil, err
		}
		if withAuth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || attempt >= c.retry.MaxAttempts {
				return 0, nil, lastErr
			}
			delay := c.backoffDelay(attempt, nil)
			if sleepErr := c.retry.Sleep(ctx, delay); sleepErr != nil {
				return 0, nil, sleepErr
			}
			continue
		}
		c.recordServerDate(resp.Header)

		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if attempt >= c.retry.MaxAttempts {
				return 0, nil, lastErr
			}
			delay := c.backoffDelay(attempt, resp.Header)
			if sleepErr := c.retry.Sleep(ctx, delay); sleepErr != nil {
				return 0, nil, sleepErr
			}
			continue
		}

		if !isRetryableResponse(resp.StatusCode, respBody) || attempt >= c.retry.MaxAttempts {
			return resp.StatusCode, respBody, nil
		}

		lastErr = &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("Drive API transient error (%d)", resp.StatusCode),
		}
		delay := c.backoffDelay(attempt, resp.Header)
		if sleepErr := c.retry.Sleep(ctx, delay); sleepErr != nil {
			return 0, nil, sleepErr
		}
	}

	if lastErr != nil {
		return 0, nil, lastErr
	}
	return 0, nil, errors.New("Drive request failed after retries")
}

const maxRetryAfter = 24 * time.Hour

func (c *Client) backoffDelay(attempt int, headers http.Header) time.Duration {
	if headers != nil {
		if d, ok := parseRetryAfter(headers.Get("Retry-After"), c.nowFunc()); ok {
			if d < 0 {
				return 0
			}
			if d > c.retry.MaxDelay {
				return c.retry.MaxDelay
			}
			return d
		}
	}
	exp := c.retry.BaseDelay
	for i := 1; i < attempt; i++ {
		if exp >= c.retry.MaxDelay/2 {
			exp = c.retry.MaxDelay
			break
		}
		exp *= 2
	}
	if exp > c.retry.MaxDelay {
		exp = c.retry.MaxDelay
	}
	delay := c.retry.Jitter(exp)
	if delay < 0 {
		return 0
	}
	if delay > c.retry.MaxDelay {
		return c.retry.MaxDelay
	}
	return delay
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) {
			return 0, false
		}
		if secs <= 0 {
			return 0, true
		}
		if secs >= float64(maxRetryAfter/time.Second) {
			return maxRetryAfter, true
		}
		return time.Duration(secs * float64(time.Second)), true
	}
	if when, err := http.ParseTime(raw); err == nil {
		d := when.Sub(now)
		if d < 0 {
			return 0, true
		}
		if d > maxRetryAfter {
			return maxRetryAfter, true
		}
		return d, true
	}
	return 0, false
}

type driveErrorEnvelope struct {
	Error struct {
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func isRetryableResponse(status int, body []byte) bool {
	switch status {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	case http.StatusForbidden:
		return hasErrorReason(body, "rateLimitExceeded") || hasErrorReason(body, "userRateLimitExceeded")
	default:
		return false
	}
}

// hasErrorReason reports whether a Drive error body lists reason among its errors.
func hasErrorReason(body []byte, reason string) bool {
	var env driveErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	for _, item := range env.Error.Errors {
		if item.Reason == reason {
			return true
		}
	}
	return false
}

func checkStatus(status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	return &APIError{
		StatusCode: status,
		Message:    fmt.Sprintf("Drive API error (%d): %s", status, strings.TrimSpace(string(body))),
	}
}

func requireNonBlank(field, val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("gdrive: empty %s", field)
	}
	return nil
}

func splitFolderPath(folderPath string) ([]string, error) {
	parts := strings.Split(folderPath, "/")
	var out []string
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return nil, fmt.Errorf("gdrive: invalid folder path segment %q in %q", seg, folderPath)
		}
		out = append(out, seg)
	}
	return out, nil
}

func escapeQueryLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `'`, `\'`)
}

// ContentMimeType infers an upload MIME type from filename when none is provided.
func ContentMimeType(name string) string {
	switch strings.ToLower(path.Ext(strings.TrimSpace(name))) {
	case ".md":
		return "text/markdown"
	case ".txt":
		return "text/plain"
	case ".csv":
		return "text/csv"
	case ".tsv":
		return "text/tab-separated-values"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".json":
		return "application/json"
	case ".toml":
		return "application/toml"
	case ".css":
		return "text/css"
	case ".html":
		return "text/html"
	case ".xml":
		return "application/xml"
	case ".svg":
		return "image/svg+xml"
	case ".tex":
		return "application/x-tex"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".pdf":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
