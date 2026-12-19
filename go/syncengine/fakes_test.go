package syncengine

// Shared test doubles for the engine: an in-memory vault, an in-memory Drive,
// and fake auth and event sinks. Every engine test and the multi-engine harness
// (harness_test.go) build on these.

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

type fakeFileEntry struct {
	data    []byte
	mtimeMs int64
}

// TODO(rename/folder-lifecycle backlog): track explicit folders so Stat reports
// exists=true, IsFolder=true for existing (including empty) directories,
// matching jsVaultPort.Stat and avoiding spurious trashDriveFolderIfEmpty runs.
type fakeVault struct {
	mu           sync.Mutex
	cfgDir       string
	files        map[string]fakeFileEntry
	trashed      map[string]fakeFileEntry
	nowMs        int64
	onWriteBytes func(relPath string, mtimeMs int64)
	onRename     func(oldPath, newPath string, mtimeMs int64)
	// onReadBytes, when set, is called (without the lock) for every ReadBytes.
	onReadBytes func(relPath string)
	// clockMs, when set, stamps writes instead of nowMs, so a harness can keep
	// vault mtimes and engine time on one clock.
	clockMs func() int64
	// onLock, when set, is called as WithOpenFileLock is entered (enter=true)
	// and left (enter=false).
	onLock func(relPath string, enter bool)
}

func newFakeVault() *fakeVault {
	return &fakeVault{
		cfgDir:  ".obsidian",
		files:   make(map[string]fakeFileEntry),
		trashed: make(map[string]fakeFileEntry),
		nowMs:   1_700_000_000_000,
	}
}

func (v *fakeVault) ConfigDir() string { return v.cfgDir }

func (v *fakeVault) SetFile(relPath, content string, mtimeMs int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.files[normalizeRelPath(relPath)] = fakeFileEntry{
		data:    []byte(content),
		mtimeMs: mtimeMs,
	}
	if mtimeMs > v.nowMs {
		v.nowMs = mtimeMs
	}
}

// RemoveWithoutTrash deletes paths directly from the vault without placing them
// in .trash, simulating a permanent/external removal.
func (v *fakeVault) RemoveWithoutTrash(paths ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, p := range paths {
		delete(v.files, normalizeRelPath(p))
	}
}

func (v *fakeVault) GetText(relPath string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.files[normalizeRelPath(relPath)]
	return string(e.data), ok
}

func (v *fakeVault) Stat(_ context.Context, relPath string) (LocalStat, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := normalizeRelPath(relPath)
	e, ok := v.files[p]
	if !ok {
		return LocalStat{}, false, nil
	}
	return LocalStat{Path: p, Size: int64(len(e.data)), MTimeMs: e.mtimeMs}, true, nil
}

func (v *fakeVault) ListAllStats(_ context.Context) ([]LocalStat, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]LocalStat, 0, len(v.files))
	for p, e := range v.files {
		out = append(out, LocalStat{Path: p, Size: int64(len(e.data)), MTimeMs: e.mtimeMs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (v *fakeVault) ReadBytes(_ context.Context, relPath string) ([]byte, LocalStat, error) {
	v.mu.Lock()
	hook := v.onReadBytes
	v.mu.Unlock()
	if hook != nil {
		hook(normalizeRelPath(relPath))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	p := normalizeRelPath(relPath)
	e, ok := v.files[p]
	if !ok {
		return nil, LocalStat{}, fmt.Errorf("vault file not found: %s", p)
	}
	return slices.Clone(e.data), LocalStat{Path: p, Size: int64(len(e.data)), MTimeMs: e.mtimeMs}, nil
}

func (v *fakeVault) WriteText(ctx context.Context, relPath, text string) (LocalStat, error) {
	return v.WriteBytes(ctx, relPath, []byte(text))
}

func (v *fakeVault) WriteBytes(_ context.Context, relPath string, data []byte) (LocalStat, error) {
	v.mu.Lock()
	p := normalizeRelPath(relPath)
	v.nowMs += 100
	mtime := v.nowMs
	if v.clockMs != nil {
		mtime = v.clockMs()
	}
	v.files[p] = fakeFileEntry{data: slices.Clone(data), mtimeMs: mtime}
	hook := v.onWriteBytes
	v.mu.Unlock()
	if hook != nil {
		hook(p, mtime)
	}
	return LocalStat{Path: p, Size: int64(len(data)), MTimeMs: mtime}, nil
}

func (v *fakeVault) renameLocked(oldPath, newPath string) (op, np string, mtimeMs int64, err error) {
	op = normalizeRelPath(oldPath)
	np = normalizeRelPath(newPath)
	e, ok := v.files[op]
	if !ok {
		return "", "", 0, fmt.Errorf("vault file not found: %s", op)
	}
	if op != np {
		if _, exists := v.files[np]; exists {
			return "", "", 0, fmt.Errorf("vault destination already exists: %s", np)
		}
	}
	delete(v.files, op)
	v.files[np] = e
	return op, np, e.mtimeMs, nil
}

// RenameQuiet renames without invoking onRename (for test harnesses that emit
// their own explicit VaultEventPayload).
func (v *fakeVault) RenameQuiet(oldPath, newPath string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, _, _, err := v.renameLocked(oldPath, newPath)
	return err
}

func (v *fakeVault) Rename(_ context.Context, oldPath, newPath string) error {
	v.mu.Lock()
	op, np, mtimeMs, err := v.renameLocked(oldPath, newPath)
	hook := v.onRename
	v.mu.Unlock()
	if err == nil && hook != nil {
		hook(op, np, mtimeMs)
	}
	return err
}

// Trash mimics Obsidian's .trash folder, which is flat: a trashed file keeps only
// its basename, and a name collision gets a " N" suffix before the extension.
func (v *fakeVault) Trash(_ context.Context, relPath string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := normalizeRelPath(relPath)
	if e, ok := v.files[p]; ok {
		v.trashed[flatTrashName(v.trashed, path.Base(p))] = e
		delete(v.files, p)
	}
	return nil
}

// flatTrashName returns base, or base with the first free " N" suffix when
// trashed already holds that name.
func flatTrashName(trashed map[string]fakeFileEntry, base string) string {
	if _, taken := trashed[base]; !taken {
		return base
	}
	stem, ext := splitTrashStemExt(base)
	for n := 1; ; n++ {
		name := fmt.Sprintf("%s %d%s", stem, n, ext)
		if _, taken := trashed[name]; !taken {
			return name
		}
	}
}

// ExistsInTrash matches a flat trash the way the real vault port must: by basename,
// allowing a " N" collision suffix, and by size.
func (v *fakeVault) ExistsInTrash(_ context.Context, relPath string, size int64) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	base := TrashBaseName(relPath)
	if base == "" {
		return false, nil
	}
	for name, e := range v.trashed {
		if !MatchesTrashBase(name, base) {
			continue
		}
		if size < 0 || int64(len(e.data)) == size {
			return true, nil
		}
	}
	return false, nil
}

func (v *fakeVault) WithOpenFileLock(ctx context.Context, relPath string, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	v.mu.Lock()
	hook := v.onLock
	v.mu.Unlock()
	if hook != nil {
		hook(relPath, true)
		defer hook(relPath, false)
	}
	return fn(ctx)
}

type fakeDriveNode struct {
	file      gdrive.DriveFile
	data      []byte
	revisions map[string][]byte
}

// otherClientStamp stands for a write or trash made by another device; tests use
// it when they change Drive directly instead of through an engine.
var otherClientStamp = syncstate.Stamp{Client: "other-client"}

// fakeFeedEntry is one recorded change in the automatic feed. A file that no
// longer exists when the feed is read is reported as removed.
// When feedDelay > 0, writtenAt/visibleAt/snapshot capture the state at write
// time so later writes do not leak into earlier polls.
type fakeFeedEntry struct {
	fileID    string
	writtenAt time.Time
	visibleAt time.Time
	snapshot  *gdrive.DriveFile
}

// feedTokenPrefix marks page tokens issued by the automatic feed.
const feedTokenPrefix = "feed-"

type fakeDrive struct {
	mu             sync.Mutex
	nextID         int
	nextRev        int
	rootID         string
	vaultShareID   string
	nodes          map[string]*fakeDriveNode
	startPageToken string
	changes        []gdrive.ChangeItem
	newStartToken  string
	failDownloadID string
	// failListChildrenID makes ListChildren fail for that folder.
	failListChildrenID string
	// failListChildrenErr, when set, is the error that listing returns (default:
	// a generic one, which Full Scan steps past).
	failListChildrenErr error
	failTrashID         string
	accountID           string
	accountErr          error
	onAccountID         func()
	onFindInParents     func()
	beforeCreateHook    func()
	beforeUpdateHook    func(fileID string)
	onListChildren      func(folderID string)
	onDownloadFile      func(fileID string)
	onGetFileMeta       func(fileID string)
	clockOffset         time.Duration
	beforePatchAppProps func(fileID string, props map[string]*string) error

	// recordFeed turns on the automatic change feed: every mutation appends an
	// entry, and GetStartPageToken / ListChanges follow page tokens the way Drive
	// does, so each engine reads the feed from its own position. Off by default:
	// single-engine tests inject entries through changes instead.
	recordFeed bool
	feed       []fakeFeedEntry
	// feedHeld delays delivery: ListChanges returns entries only up to
	// feedVisible until ReleaseFeed publishes more (real Drive: about 1–3 s).
	feedHeld    bool
	feedVisible int
	// feedDelay, when positive, holds each runtime feed entry until now >=
	// writtenAt + feedDelay and serves its write-time snapshot so later writes
	// cannot leak early into an earlier poll.
	feedDelay time.Duration
	feedNow   func() time.Time
	// mutations counts every content, metadata or trash change, so a harness
	// can tell when a round of syncing changed nothing.
	mutations int
	// feedPageSize, when positive, splits the automatic feed into pages of at
	// most this many entries, like Drive's pageSize.
	feedPageSize int
	// beforeListChanges, when set, runs before each ListChanges call; a non-nil
	// error fails that call.
	beforeListChanges func(pageToken string) error
	// ensureSyncRootErr, when set, makes EnsureSyncRoot (and FindSyncRoot) fail.
	ensureSyncRootErr error
	// syncRootAbsent, when true, makes FindSyncRoot return (zero, false, nil) until EnsureSyncRoot creates it.
	syncRootAbsent bool
}

func newFakeDrive() *fakeDrive {
	d := &fakeDrive{
		nextID:         1,
		nextRev:        1,
		vaultShareID:   "vs-root",
		rootID:         "vault-root",
		nodes:          make(map[string]*fakeDriveNode),
		startPageToken: "tok-1",
		newStartToken:  "tok-2",
		accountID:      "acct-1",
	}
	d.nodes[d.vaultShareID] = &fakeDriveNode{
		file: gdrive.DriveFile{ID: d.vaultShareID, Name: "VaultShare", MimeType: gdrive.FolderMimeType, Version: 1},
	}
	d.nodes[d.rootID] = &fakeDriveNode{
		file: gdrive.DriveFile{ID: d.rootID, Name: "MyVault", MimeType: gdrive.FolderMimeType, Parents: []string{d.vaultShareID}, Version: 1},
	}
	return d
}

func (d *fakeDrive) genID(prefix string) string {
	d.nextID++
	return fmt.Sprintf("%s-%d", prefix, d.nextID)
}

func (d *fakeDrive) genRev() string {
	d.nextRev++
	return fmt.Sprintf("rev-%d", d.nextRev)
}

func cloneDriveFile(df gdrive.DriveFile) gdrive.DriveFile {
	df.Parents = slices.Clone(df.Parents)
	df.AppProperties = maps.Clone(df.AppProperties)
	return df
}

func formatFakeDriveTime(mtimeMs int64) string {
	if mtimeMs <= 0 {
		return ""
	}
	return time.UnixMilli(mtimeMs).UTC().Format(time.RFC3339Nano)
}

func (d *fakeDrive) hasTrashedAncestorLocked(parentID string) bool {
	seen := make(map[string]bool)
	cur := parentID
	for cur != "" && !seen[cur] {
		seen[cur] = true
		n, ok := d.nodes[cur]
		if !ok {
			return false
		}
		if n.file.Trashed {
			return true
		}
		if len(n.file.Parents) == 0 {
			return false
		}
		cur = n.file.Parents[0]
	}
	return false
}

func (d *fakeDrive) SeedFolder(parentID, name string) gdrive.DriveFile {
	d.mu.Lock()
	defer d.mu.Unlock()
	id := d.genID("fld")
	df := gdrive.DriveFile{
		ID:           id,
		Name:         name,
		MimeType:     gdrive.FolderMimeType,
		Parents:      []string{parentID},
		Trashed:      d.hasTrashedAncestorLocked(parentID),
		ModifiedTime: formatFakeDriveTime(1_700_000_000_000),
		Version:      1,
	}
	d.nodes[id] = &fakeDriveNode{file: df}
	d.recordLocked(id)
	return cloneDriveFile(df)
}

func (d *fakeDrive) SeedFile(parentID, name, content string, mtimeMs int64, headRev string) gdrive.DriveFile {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seedFileLocked(parentID, name, []byte(content), mtimeMs, headRev)
}

func (d *fakeDrive) seedFileLocked(parentID, name string, data []byte, mtimeMs int64, headRev string) gdrive.DriveFile {
	id := d.genID("file")
	if headRev == "" {
		headRev = d.genRev()
	}
	m := md5.Sum(data)
	s := sha256.Sum256(data)
	df := gdrive.DriveFile{
		ID:             id,
		Name:           name,
		MimeType:       gdrive.ContentMimeType(name),
		Parents:        []string{parentID},
		Trashed:        d.hasTrashedAncestorLocked(parentID),
		ModifiedTime:   formatFakeDriveTime(mtimeMs),
		Size:           strconv.Itoa(len(data)),
		MD5Checksum:    hex.EncodeToString(m[:]),
		SHA256Checksum: hex.EncodeToString(s[:]),
		HeadRevisionID: headRev,
		Version:        1,
	}
	d.nodes[id] = &fakeDriveNode{
		file:      df,
		data:      slices.Clone(data),
		revisions: map[string][]byte{headRev: slices.Clone(data)},
	}
	d.recordLocked(id)
	return cloneDriveFile(df)
}

func (d *fakeDrive) UpdateRemoteFile(fileID, content string, mtimeMs int64) gdrive.DriveFile {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.updateRemoteFileLocked(fileID, content, mtimeMs, false)
}

func (d *fakeDrive) updateRemoteFileLocked(fileID, content string, mtimeMs int64, clearWrite bool) gdrive.DriveFile {
	n, ok := d.nodes[fileID]
	if !ok {
		panic("fakeDrive.UpdateRemoteFile: unknown fileID " + fileID)
	}
	rev := d.genRev()
	b := []byte(content)
	m := md5.Sum(b)
	s := sha256.Sum256(b)
	n.data = b
	n.file.ModifiedTime = formatFakeDriveTime(mtimeMs)
	n.file.Size = strconv.Itoa(len(b))
	n.file.MD5Checksum = hex.EncodeToString(m[:])
	n.file.SHA256Checksum = hex.EncodeToString(s[:])
	n.file.HeadRevisionID = rev
	n.file.Version++
	if clearWrite {
		n.file.Write = nil
	}
	n.revisions[rev] = slices.Clone(b)
	d.recordLocked(fileID)
	return cloneDriveFile(n.file)
}

func (d *fakeDrive) FindSyncRoot(_ context.Context, _ string) (gdrive.SyncRootIDs, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ensureSyncRootErr != nil {
		return gdrive.SyncRootIDs{}, false, d.ensureSyncRootErr
	}
	if d.syncRootAbsent {
		return gdrive.SyncRootIDs{}, false, nil
	}
	if _, ok := d.nodes[d.rootID]; !ok {
		return gdrive.SyncRootIDs{}, false, nil
	}
	return gdrive.SyncRootIDs{
		VaultShareFolderID: d.vaultShareID,
		RootFolderID:       d.rootID,
	}, true, nil
}

func (d *fakeDrive) EnsureSyncRoot(_ context.Context, rootName string) (gdrive.SyncRootIDs, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ensureSyncRootErr != nil {
		return gdrive.SyncRootIDs{}, d.ensureSyncRootErr
	}
	d.syncRootAbsent = false
	if _, ok := d.nodes[d.vaultShareID]; !ok {
		d.nodes[d.vaultShareID] = &fakeDriveNode{
			file: gdrive.DriveFile{ID: d.vaultShareID, Name: "VaultShare", MimeType: gdrive.FolderMimeType, Version: 1},
		}
	}
	if _, ok := d.nodes[d.rootID]; !ok {
		if rootName == "" {
			rootName = "MyVault"
		}
		newID := d.genID("vault-root")
		d.rootID = newID
		d.nodes[newID] = &fakeDriveNode{
			file: gdrive.DriveFile{ID: newID, Name: rootName, MimeType: gdrive.FolderMimeType, Parents: []string{d.vaultShareID}, Version: 1},
		}
		d.recordLocked(newID)
	}
	return gdrive.SyncRootIDs{
		VaultShareFolderID: d.vaultShareID,
		RootFolderID:       d.rootID,
	}, nil
}

func (d *fakeDrive) ListChildren(_ context.Context, folderID string) ([]gdrive.DriveFile, []gdrive.DriveFile, error) {
	d.mu.Lock()
	hook := d.onListChildren
	d.mu.Unlock()
	if hook != nil {
		hook(folderID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failListChildrenID != "" && d.failListChildrenID == folderID {
		if d.failListChildrenErr != nil {
			return nil, nil, d.failListChildrenErr
		}
		return nil, nil, errors.New("injected ListChildren error")
	}
	var folders, files []gdrive.DriveFile
	for _, n := range d.nodes {
		if n.file.Trashed || !slices.Contains(n.file.Parents, folderID) {
			continue
		}
		if n.file.MimeType == gdrive.FolderMimeType {
			folders = append(folders, cloneDriveFile(n.file))
		} else if !gdrive.IsGoogleNativeDoc(n.file.MimeType) {
			files = append(files, cloneDriveFile(n.file))
		}
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].ID < folders[j].ID })
	sort.Slice(files, func(i, j int) bool { return files[i].ID < files[j].ID })
	return folders, files, nil
}

func (d *fakeDrive) FindInParents(_ context.Context, parentIDs []string, name string) ([]gdrive.DriveFile, error) {
	d.mu.Lock()
	hook := d.onFindInParents
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []gdrive.DriveFile
	for _, n := range d.nodes {
		if n.file.Trashed || n.file.Name != name || n.file.MimeType == gdrive.FolderMimeType || gdrive.IsGoogleNativeDoc(n.file.MimeType) {
			continue
		}
		for _, pid := range parentIDs {
			if slices.Contains(n.file.Parents, pid) {
				out = append(out, cloneDriveFile(n.file))
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (d *fakeDrive) GetFileMeta(_ context.Context, fileID string) (gdrive.DriveFile, bool, error) {
	d.mu.Lock()
	hook := d.onGetFileMeta
	d.mu.Unlock()
	if hook != nil {
		hook(fileID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return gdrive.DriveFile{}, false, nil
	}
	return cloneDriveFile(n.file), true, nil
}

func (d *fakeDrive) DownloadFile(_ context.Context, fileID string) ([]byte, error) {
	d.mu.Lock()
	hook := d.onDownloadFile
	d.mu.Unlock()
	if hook != nil {
		hook(fileID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failDownloadID != "" && d.failDownloadID == fileID {
		return nil, errors.New("injected download error")
	}
	n, ok := d.nodes[fileID]
	if !ok {
		return nil, &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	if n.file.MimeType == gdrive.FolderMimeType {
		return nil, &gdrive.APIError{StatusCode: 403, Message: "Folders cannot be downloaded: " + fileID}
	}
	return slices.Clone(n.data), nil
}

func (d *fakeDrive) DownloadRevision(_ context.Context, fileID, revisionID string) ([]byte, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return nil, false, nil
	}
	b, ok := n.revisions[revisionID]
	if !ok {
		return nil, false, nil
	}
	return slices.Clone(b), true, nil
}

// CreateFile stores stamp as the new file's write stamp, like Drive storing the
// appProperties sent with the upload. Duplicate names in parentID are permitted
// so multi-client race tests (BeforeNextCreate) can exercise Drive's no-unique-
// name race window.
func (d *fakeDrive) CreateFile(_ context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	d.mu.Lock()
	hook := d.beforeCreateHook
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	if stamp.Client == "" {
		return gdrive.DriveFile{}, gdrive.ErrInvalidStamp
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	df := d.seedFileLocked(parentID, name, data, mtimeMs, "")
	n := d.nodes[df.ID]
	if mimeType != "" {
		n.file.MimeType = mimeType
	}
	s := stamp
	n.file.Write = &s
	return cloneDriveFile(n.file), nil
}

// UpdateFile replaces the content, sets the write stamp and clears any trash
// stamp in one step, as the real client's single request does.
func (d *fakeDrive) UpdateFile(_ context.Context, fileID, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	d.mu.Lock()
	hook := d.beforeUpdateHook
	d.mu.Unlock()
	if hook != nil {
		hook(fileID)
	}
	if stamp.Client == "" {
		return gdrive.DriveFile{}, gdrive.ErrInvalidStamp
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return gdrive.DriveFile{}, &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	rev := d.genRev()
	m := md5.Sum(data)
	sh := sha256.Sum256(data)
	n.data = slices.Clone(data)
	n.file.ModifiedTime = formatFakeDriveTime(mtimeMs)
	n.file.Size = strconv.Itoa(len(data))
	n.file.MD5Checksum = hex.EncodeToString(m[:])
	n.file.SHA256Checksum = hex.EncodeToString(sh[:])
	n.file.HeadRevisionID = rev
	n.file.Version++
	if mimeType != "" {
		n.file.MimeType = mimeType
	}
	n.revisions[rev] = slices.Clone(data)
	s := stamp
	n.file.Write = &s
	n.file.Trash = nil
	d.recordLocked(fileID)
	return cloneDriveFile(n.file), nil
}

func (d *fakeDrive) MoveRenameFile(_ context.Context, fileID, newParentID, _, newName string) (gdrive.DriveFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return gdrive.DriveFile{}, &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	if newParentID != "" {
		n.file.Parents = []string{newParentID}
		if !n.file.ExplicitlyTrashed {
			n.file.Trashed = d.hasTrashedAncestorLocked(newParentID)
		}
	}
	if newName != "" {
		n.file.Name = newName
	}
	n.file.Version++
	d.recordLocked(fileID)
	return cloneDriveFile(n.file), nil
}

// TrashFile trashes fileID and sets its trash stamp in one step.
func (d *fakeDrive) TrashFile(_ context.Context, fileID string, stamp syncstate.Stamp) error {
	if stamp.Client == "" {
		return gdrive.ErrInvalidStamp
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failTrashID != "" && d.failTrashID == fileID {
		return errors.New("injected trash error")
	}
	if _, ok := d.nodes[fileID]; !ok {
		return &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	s := stamp
	d.nodes[fileID].file.Trash = &s
	d.setTrashedLocked(fileID, true)
	return nil
}

// SetTrashed explicitly trashes or restores id under d.mu (for tests simulating
// external Drive UI trash/restore actions).
func (d *fakeDrive) SetTrashed(id string, trashed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setTrashedLocked(id, trashed)
}

// setTrashedLocked trashes or restores id explicitly and, as Drive does for a
// folder, everything inside it by inheritance. The feed gets the item's own entry
// first and one entry per inherited item after it, the order live test V6 saw.
// Restoring a folder leaves alone items inside it that were trashed explicitly.
// Caller holds d.mu.
func (d *fakeDrive) setTrashedLocked(id string, trashed bool) {
	n, ok := d.nodes[id]
	if !ok {
		return
	}
	n.file.Trashed = trashed
	n.file.ExplicitlyTrashed = trashed
	n.file.Version++
	if !trashed {
		n.file.Trash = nil // untrash clears the trash stamp
	}
	d.recordLocked(id)
	d.inheritTrashLocked(id, trashed)
}

// inheritTrashLocked applies a folder's trash state to its descendants that were
// not trashed explicitly. Caller holds d.mu.
func (d *fakeDrive) inheritTrashLocked(folderID string, trashed bool) {
	if d.nodes[folderID].file.MimeType != gdrive.FolderMimeType {
		return
	}
	children := make([]string, 0)
	for childID, c := range d.nodes {
		if slices.Contains(c.file.Parents, folderID) && !c.file.ExplicitlyTrashed {
			children = append(children, childID)
		}
	}
	sort.Strings(children)
	for _, childID := range children {
		d.nodes[childID].file.Trashed = trashed
		d.recordLocked(childID)
		d.inheritTrashLocked(childID, trashed)
	}
}

func (d *fakeDrive) UntrashFile(_ context.Context, fileID string) (gdrive.DriveFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return gdrive.DriveFile{}, &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	n.file.ExplicitlyTrashed = false
	n.file.Trash = nil
	parentTrashed := len(n.file.Parents) > 0 && d.hasTrashedAncestorLocked(n.file.Parents[0])
	n.file.Trashed = parentTrashed
	n.file.Version++
	d.recordLocked(fileID)
	if !parentTrashed {
		d.inheritTrashLocked(fileID, false)
	}
	return cloneDriveFile(n.file), nil
}

// ServerClockOffset returns the configured simulated server-minus-local offset.
func (d *fakeDrive) ServerClockOffset() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.clockOffset
}

// PatchAppProperties models live test V7 semantics: pre-flight byte-limit
// validation, merge with nil-deletion, 30-key cap (HTTP 403), monotonic
// Version bump, ModifiedTime advance, and feed entry emission even on no-ops.
func (d *fakeDrive) PatchAppProperties(_ context.Context, fileID string, props map[string]*string) (gdrive.DriveFile, error) {
	d.mu.Lock()
	hook := d.beforePatchAppProps
	d.mu.Unlock()
	if hook != nil {
		if err := hook(fileID, props); err != nil {
			return gdrive.DriveFile{}, err
		}
	}
	if strings.TrimSpace(fileID) == "" {
		return gdrive.DriveFile{}, fmt.Errorf("%w: empty fileID", gdrive.ErrInvalidAppProperty)
	}
	if err := gdrive.ValidateAppProperties(props); err != nil {
		return gdrive.DriveFile{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return gdrive.DriveFile{}, &gdrive.APIError{StatusCode: 404, Message: "File not found: " + fileID}
	}
	merged := maps.Clone(n.file.AppProperties)
	if merged == nil {
		merged = make(map[string]string, len(props))
	}
	for k, v := range props {
		if v == nil {
			delete(merged, k)
		} else {
			merged[k] = *v
		}
	}
	if len(merged) > gdrive.MaxAppPropertyKeys {
		return gdrive.DriveFile{}, &gdrive.APIError{
			StatusCode: 403,
			Message:    `{"error":{"code":403,"errors":[{"reason":"propertyCountLimitExceeded"}]}}`,
		}
	}
	if len(merged) == 0 {
		n.file.AppProperties = nil
	} else {
		n.file.AppProperties = merged
	}
	n.file.Version++
	nextMs := time.Now().UnixMilli()
	if prev, err := time.Parse(time.RFC3339Nano, n.file.ModifiedTime); err == nil && prev.UnixMilli() >= nextMs {
		nextMs = prev.UnixMilli() + 1
	}
	n.file.ModifiedTime = formatFakeDriveTime(nextMs)
	d.recordLocked(fileID)
	return cloneDriveFile(n.file), nil
}

func (d *fakeDrive) AccountID(_ context.Context) (string, error) {
	d.mu.Lock()
	hook := d.onAccountID
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accountErr != nil {
		return "", d.accountErr
	}
	return d.accountID, nil
}

func (d *fakeDrive) EnsureFolderPath(_ context.Context, rootID, relDir string) (string, []syncstate.FolderRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	relDir = normalizeRelPath(relDir)
	if relDir == "" {
		return rootID, nil, nil
	}
	curID := rootID
	var records []syncstate.FolderRecord
	var built string
	for _, seg := range strings.Split(relDir, "/") {
		if built == "" {
			built = seg
		} else {
			built += "/" + seg
		}
		// Duplicate folders are allowed; pick the smallest ID, as the design's
		// canonical-folder rule does, so the choice never depends on map order.
		var found *gdrive.DriveFile
		for _, n := range d.nodes {
			if !n.file.Trashed && n.file.MimeType == gdrive.FolderMimeType && n.file.Name == seg && slices.Contains(n.file.Parents, curID) {
				if found == nil || n.file.ID < found.ID {
					f := n.file
					found = &f
				}
			}
		}
		if found == nil {
			id := d.genID("fld")
			modTime := formatFakeDriveTime(1_700_000_000_000)
			df := gdrive.DriveFile{
				ID:           id,
				Name:         seg,
				MimeType:     gdrive.FolderMimeType,
				Parents:      []string{curID},
				Trashed:      d.hasTrashedAncestorLocked(curID),
				ModifiedTime: modTime,
				Version:      1,
			}
			d.nodes[id] = &fakeDriveNode{file: df}
			d.recordLocked(id)
			records = append(records, syncstate.FolderRecord{
				DriveFolderID: id,
				ParentID:      curID,
				Name:          seg,
				Path:          built,
				ModifiedTime:  modTime,
			})
			curID = id
		} else {
			records = append(records, syncstate.FolderRecord{
				DriveFolderID: found.ID,
				ParentID:      curID,
				Name:          seg,
				Path:          built,
				ModifiedTime:  found.ModifiedTime,
			})
			curID = found.ID
		}
	}
	return curID, records, nil
}

func (d *fakeDrive) GetStartPageToken(_ context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.recordFeed {
		return feedTokenPrefix + strconv.Itoa(d.visibleFeedEndLocked()), nil
	}
	return d.startPageToken, nil
}

// ListChanges returns injected entries (changes) first. With recordFeed it then
// returns the automatic feed from pageToken up to the visible end, like Drive:
// each file at most once, at its latest position, with its current state; a file
// that no longer exists is reported as removed.
func (d *fakeDrive) ListChanges(_ context.Context, pageToken string) (gdrive.ChangePage, error) {
	d.mu.Lock()
	hook := d.beforeListChanges
	d.mu.Unlock()
	if hook != nil {
		if err := hook(pageToken); err != nil {
			return gdrive.ChangePage{}, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.recordFeed {
		out := slices.Clone(d.changes)
		d.changes = nil
		return gdrive.ChangePage{
			Changes:           out,
			NewStartPageToken: d.newStartToken,
		}, nil
	}
	// Check the token before taking injected entries, so an error loses none.
	from, err := strconv.Atoi(strings.TrimPrefix(pageToken, feedTokenPrefix))
	if err != nil || !strings.HasPrefix(pageToken, feedTokenPrefix) || from < 0 || from > len(d.feed) {
		return gdrive.ChangePage{}, &gdrive.APIError{StatusCode: 400, Message: "invalid page token: " + pageToken}
	}
	out := slices.Clone(d.changes)
	d.changes = nil
	// A token is never moved backwards: past the visible end there is nothing yet.
	end := max(d.visibleFeedEndLocked(), from)
	// Like Drive, each file appears once in the range read, at its latest change;
	// pages are then cut from that list.
	last := make(map[string]int, end-from)
	for i := from; i < end; i++ {
		last[d.feed[i].fileID] = i
	}
	var picks []int
	for i := from; i < end; i++ {
		if last[d.feed[i].fileID] == i {
			picks = append(picks, i)
		}
	}
	next := ""
	if d.feedPageSize > 0 && len(picks) > d.feedPageSize {
		picks = picks[:d.feedPageSize]
		next = feedTokenPrefix + strconv.Itoa(picks[len(picks)-1]+1)
	}
	for _, i := range picks {
		e := d.feed[i]
		if d.feedDelay > 0 && !e.writtenAt.IsZero() {
			if e.snapshot == nil {
				out = append(out, gdrive.ChangeItem{FileID: e.fileID, Removed: true})
				continue
			}
			f := cloneDriveFile(*e.snapshot)
			out = append(out, gdrive.ChangeItem{FileID: e.fileID, File: &f})
			continue
		}
		n, ok := d.nodes[e.fileID]
		if !ok {
			out = append(out, gdrive.ChangeItem{FileID: e.fileID, Removed: true})
			continue
		}
		f := cloneDriveFile(n.file)
		out = append(out, gdrive.ChangeItem{FileID: e.fileID, File: &f})
	}
	if next != "" {
		return gdrive.ChangePage{Changes: out, NextPageToken: next}, nil
	}
	return gdrive.ChangePage{
		Changes:           out,
		NewStartPageToken: feedTokenPrefix + strconv.Itoa(end),
	}, nil
}

// PurgeFile deletes fileID permanently, as emptying the Drive trash does; the
// feed reports it (and any descendants if it is a folder) as removed.
func (d *fakeDrive) PurgeFile(fileID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.purgeLocked(fileID)
}

func (d *fakeDrive) purgeLocked(id string) {
	n, ok := d.nodes[id]
	if ok && n.file.MimeType == gdrive.FolderMimeType {
		var children []string
		for childID, c := range d.nodes {
			if slices.Contains(c.file.Parents, id) {
				children = append(children, childID)
			}
		}
		sort.Strings(children)
		for _, childID := range children {
			d.purgeLocked(childID)
		}
	}
	delete(d.nodes, id)
	d.recordLocked(id)
}

// SetFeedDelay enables per-entry propagation delay on the automatic change feed
// using now as the clock (defaults to time.Now when nil). Initial items seeded
// before SetFeedDelay remain immediately visible at t=0.
func (d *fakeDrive) SetFeedDelay(delay time.Duration, now func() time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.feedDelay = delay
	d.feedNow = now
}

// SetFailDownload makes DownloadFile fail for fileID ("" clears the fault).
func (d *fakeDrive) SetFailDownload(fileID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failDownloadID = fileID
}

// SetAccount sets the simulated Google Drive permission ID and optional error.
func (d *fakeDrive) SetAccount(accountID string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.accountID = accountID
	d.accountErr = err
}

// SetFeedPageSize sets the maximum number of entries returned per ListChanges page.
func (d *fakeDrive) SetFeedPageSize(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.feedPageSize = n
}

// SetBeforeListChanges installs or clears the hook called before each ListChanges.
func (d *fakeDrive) SetBeforeListChanges(fn func(pageToken string) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beforeListChanges = fn
}

// SetOnListChildren installs or clears the hook called on each ListChildren.
func (d *fakeDrive) SetOnListChildren(fn func(folderID string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onListChildren = fn
}

// SetOnDownloadFile installs or clears the hook called on each DownloadFile.
func (d *fakeDrive) SetOnDownloadFile(fn func(fileID string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onDownloadFile = fn
}

// SetBeforeUpdateHook installs or clears the hook called before each UpdateFile.
func (d *fakeDrive) SetBeforeUpdateHook(fn func(fileID string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beforeUpdateHook = fn
}

// SeedRootAppProps merges props into the sync root's AppProperties without
// recording a feed entry (for seeding pre-existing stale peer keys before t=0).
func (d *fakeDrive) SeedRootAppProps(props map[string]string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[d.rootID]
	if !ok {
		return
	}
	merged := maps.Clone(n.file.AppProperties)
	if merged == nil {
		merged = make(map[string]string, len(props))
	}
	for k, v := range props {
		merged[k] = v
	}
	n.file.AppProperties = merged
}

func (d *fakeDrive) nowTime() time.Time {
	if d.feedNow != nil {
		return d.feedNow()
	}
	return time.Now()
}

// feedEntryWriteTime returns the write timestamp of the feed entry matching
// (fileID, version, headRev), or zero if it was seeded before feedDelay was enabled.
func (d *fakeDrive) feedEntryWriteTime(fileID string, version int64, headRev string) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := len(d.feed) - 1; i >= 0; i-- {
		e := d.feed[i]
		if e.fileID != fileID || e.snapshot == nil || e.writtenAt.IsZero() {
			continue
		}
		if e.snapshot.Version == version && e.snapshot.HeadRevisionID == headRev {
			return e.writtenAt
		}
	}
	return time.Time{}
}

// recordLocked notes a change to id: it counts as a mutation and, with
// recordFeed, is appended to the feed. Caller holds d.mu.
func (d *fakeDrive) recordLocked(id string) {
	d.mutations++
	if d.recordFeed {
		entry := fakeFeedEntry{fileID: id}
		if d.feedDelay > 0 {
			writtenAt := d.nowTime()
			entry.writtenAt = writtenAt
			entry.visibleAt = writtenAt.Add(d.feedDelay)
			if n, ok := d.nodes[id]; ok {
				snap := cloneDriveFile(n.file)
				entry.snapshot = &snap
			}
		}
		d.feed = append(d.feed, entry)
	}
}

func (d *fakeDrive) visibleFeedEndLocked() int {
	limit := len(d.feed)
	if d.feedHeld {
		limit = min(d.feedVisible, len(d.feed))
	}
	if d.feedDelay > 0 {
		now := d.nowTime()
		for i := range limit {
			if !d.feed[i].visibleAt.IsZero() && d.feed[i].visibleAt.After(now) {
				return i
			}
		}
	}
	return limit
}

// HoldFeed stops delivering new feed entries until ReleaseFeed, modelling the
// delay between a write and its feed entry.
func (d *fakeDrive) HoldFeed() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.feedHeld {
		d.feedHeld = true
		d.feedVisible = len(d.feed)
	}
}

// ReleaseFeed publishes the next n held feed entries (n < 0: all of them, and
// stop holding). It reports how many entries are still held.
func (d *fakeDrive) ReleaseFeed(n int) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n < 0 || !d.feedHeld {
		d.feedHeld = false
		return 0
	}
	d.feedVisible = min(d.feedVisible+n, len(d.feed))
	return len(d.feed) - d.feedVisible
}

// PruneRevisions drops every stored revision of fileID except the head, as
// Drive does after 30 days or 100 newer revisions.
func (d *fakeDrive) PruneRevisions(fileID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[fileID]
	if !ok {
		return
	}
	for rev := range n.revisions {
		if rev != n.file.HeadRevisionID {
			delete(n.revisions, rev)
		}
	}
}

// Mutations returns how many changes Drive has applied so far.
func (d *fakeDrive) Mutations() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mutations
}

// LiveTree returns path -> content for every live (untrashed) file under the
// sync root, and the paths that hold more than one live file or folder.
func (d *fakeDrive) LiveTree() (files map[string]string, duplicates []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	files = make(map[string]string)
	seen := make(map[string]int)
	var walk func(folderID, prefix string)
	walk = func(folderID, prefix string) {
		ids := make([]string, 0)
		for id, n := range d.nodes {
			if !n.file.Trashed && slices.Contains(n.file.Parents, folderID) {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		for _, id := range ids {
			n := d.nodes[id]
			p := path.Join(prefix, n.file.Name)
			seen[p]++
			if seen[p] == 2 {
				duplicates = append(duplicates, p)
			}
			if n.file.MimeType == gdrive.FolderMimeType {
				walk(id, p)
			} else if seen[p] == 1 {
				files[p] = string(n.data)
			}
		}
	}
	walk(d.rootID, "")
	sort.Strings(duplicates)
	return files, duplicates
}

type fakeAuth struct {
	mu    sync.Mutex
	token string
	// logoutErr, when set, makes Logout fail (keeping the token).
	logoutErr error
	// logoutCtxErr records ctx.Err() as seen by the last Logout.
	logoutCtxErr error
	// setErr, when set, makes SetRefreshToken fail (the token isn't saved).
	setErr error
}

func (a *fakeAuth) LoadFromSecrets(_ context.Context) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token != "", nil
}

func (a *fakeAuth) HasRefreshToken() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token != ""
}

func (a *fakeAuth) SetRefreshToken(_ context.Context, token string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setErr != nil {
		return a.setErr
	}
	a.token = token
	return nil
}

func (a *fakeAuth) Logout(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.logoutCtxErr = ctx.Err()
	if a.logoutErr != nil {
		return a.logoutErr
	}
	a.token = ""
	return nil
}

type fakeSink struct {
	mu      sync.Mutex
	notices []string
	events  []settings.GlobalStatusEvent
}

func (s *fakeSink) EmitGlobalStatus(ev settings.GlobalStatusEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *fakeSink) EmitLog(_ settings.LogEntry) {}

func (s *fakeSink) EmitNotice(message string) {
	s.mu.Lock()
	s.notices = append(s.notices, message)
	s.mu.Unlock()
}

func newTestEngine(t *testing.T) (*Engine, *fakeVault, *fakeDrive, *fakeAuth, *fakeSink) {
	t.Helper()
	return newTestEngineWithStore(t, syncstate.NewMemoryStore())
}

// newTestEngineWithStore is newTestEngine backed by store (for fault injection).
func newTestEngineWithStore(t *testing.T, store syncstate.Store) (*Engine, *fakeVault, *fakeDrive, *fakeAuth, *fakeSink) {
	t.Helper()
	v := newFakeVault()
	d := newFakeDrive()
	a := &fakeAuth{token: "refresh-tok"}
	s := &fakeSink{}
	now := time.UnixMilli(1_700_000_000_000)
	eng := NewEngine(EngineDeps{
		Vault: v,
		Drive: d,
		Auth:  a,
		Store: store,
		Sink:  s,
		Now: func() time.Time {
			return now
		},
		WorkerCount: 2,
	})
	t.Cleanup(eng.Close)
	return eng, v, d, a, s
}

// Test access to coordinator state, by message like any other caller.

// gateClosedForTest reports whether the drain gate is closed.
func (e *Engine) gateClosedForTest() bool {
	return call(e, func(r chan bool) any { return msgGateClosedForTest{reply: r} })
}

// takeJobIgnoringHoldsForTest takes the next queued task even while sync is held,
// or nil when none is runnable.
func (e *Engine) takeJobIgnoringHoldsForTest() *SyncTask {
	return call(e, func(r chan *SyncTask) any { return msgTakeJob{ignoreHolds: true, reply: r} })
}

func (e *Engine) queueCountsForTest() (high, bulk, inFlight int) {
	c := call(e, func(r chan queueStatus) any { return msgQueueCounts{reply: r} })
	return c.high, c.bulk, c.inFlight
}

func (e *Engine) isQueuedForTest(path string) bool {
	return call(e, func(r chan bool) any { return msgIsQueued{path: path, reply: r} })
}

// retryAttemptsForTest returns how many times path's task has failed in a row
// (0 when it isn't in the retry set).
func (e *Engine) retryAttemptsForTest(path string) int {
	return call(e, func(r chan int) any { return msgRetryAttemptsForTest{path: path, reply: r} })
}

// fileNamed returns the Drive file called name (trashed or not), failing the
// test unless there is exactly one.
func (d *fakeDrive) fileNamed(t *testing.T, name string) gdrive.DriveFile {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []gdrive.DriveFile
	for _, n := range d.nodes {
		if n.file.Name == name {
			found = append(found, cloneDriveFile(n.file))
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one Drive file named %q, found %d", name, len(found))
	}
	return found[0]
}

// GetFoldersByName returns the ID of the canonical live folder called name.
func (d *fakeDrive) GetFoldersByName(t *testing.T, name string) string {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []string
	for id, n := range d.nodes {
		if n.file.Name == name && n.file.MimeType == gdrive.FolderMimeType && !n.file.Trashed {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		t.Fatalf("no folder named %q", name)
	}
	sort.Strings(ids)
	return ids[0]
}

// ExternalEdit changes the content of the file called name as another app would:
// a new revision with no write stamp and a deterministic timestamp.
func (d *fakeDrive) ExternalEdit(t *testing.T, name, content string) {
	t.Helper()
	df := d.fileNamed(t, name)
	mtimeMs := int64(1_700_000_001_000)
	if parsed, err := time.Parse(time.RFC3339Nano, df.ModifiedTime); err == nil {
		mtimeMs = parsed.UnixMilli() + 1000
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.updateRemoteFileLocked(df.ID, content, mtimeMs, true)
}
