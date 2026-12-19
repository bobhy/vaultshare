package syncengine

// Shared test helpers consolidated from across the syncengine test suite.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// startedEngine returns a test engine started with cfg (without background
// loops). Cleanup is registered by newTestEngine via eng.Close.
func startedEngine(t *testing.T, cfg settings.PluginSettings) (*Engine, *fakeVault, *fakeDrive, *fakeSink) {
	t.Helper()
	eng, v, d, _, s := newTestEngine(t)
	if err := eng.Start(context.Background(), cfg, "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	eng.SetVisible(true)
	return eng, v, d, s
}

// syncedNote seeds relPath with the same content on both sides and runs the
// baseline sync, returning the Drive file.
func syncedNote(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, parentID, relPath, content string) gdrive.DriveFile {
	t.Helper()
	v.SetFile(relPath, content, 1_700_000_000_100)
	_, name := splitParentAndName(relPath)
	df := d.SeedFile(parentID, name, content, 1_700_000_000_100, "rev-1")
	if err := eng.resolvePath(context.Background(), relPath); err != nil {
		t.Fatalf("baseline sync %s: %v", relPath, err)
	}
	return df
}

// syncedNotes seeds and baseline-syncs n notes f00.md, f01.md, ... at the vault root.
func syncedNotes(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, n int) []gdrive.DriveFile {
	t.Helper()
	files := make([]gdrive.DriveFile, n)
	for i := range files {
		files[i] = syncedNote(t, eng, v, d, d.rootID, fmt.Sprintf("f%02d.md", i), fmt.Sprintf("content %d", i))
	}
	return files
}

// seedCachedFolders creates Drive folders under the root and records them in
// the cache, as earlier scans would have.
func seedCachedFolders(t *testing.T, eng *Engine, d *fakeDrive, names ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(names))
	for _, n := range names {
		f := d.SeedFolder(d.rootID, n)
		if err := eng.cache.PutFolders(context.Background(), []syncstate.FolderRecord{{DriveFolderID: f.ID, ParentID: d.rootID, Name: n, Path: n}}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	return ids
}

// runNextTask pops and executes a single queued task, returning false when the
// queue has no runnable task.
func runNextTask(t *testing.T, ctx context.Context, eng *Engine, ignoreHolds bool) bool {
	t.Helper()
	var task *SyncTask
	if ignoreHolds {
		task = eng.takeJobIgnoringHoldsForTest()
	} else {
		task = eng.tryTakeJob()
	}
	if task == nil {
		return false
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	if err != nil {
		t.Fatalf("executeTask(%+v): %v", task, err)
	}
	return true
}

func drainQueueForTest(t *testing.T, ctx context.Context, eng *Engine) {
	t.Helper()
	for runNextTask(t, ctx, eng, false) {
	}
}

// runQueueIgnoringPause executes every queued task, even while the engine is
// paused, the way workers would after Resume.
func runQueueIgnoringPause(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	for runNextTask(t, ctx, eng, true) {
	}
}

// purgeDriveFiles deletes files from the fake Drive outright (Drive 404s from now on).
func purgeDriveFiles(d *fakeDrive, files []gdrive.DriveFile) {
	for _, f := range files {
		d.PurgeFile(f.ID)
	}
}

// removeLocalFiles makes local files vanish with no trash copy and no delete event.
func removeLocalFiles(v *fakeVault, files []gdrive.DriveFile) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Name
	}
	v.RemoveWithoutTrash(paths...)
}

// noticesOf joins the sink's Notices.
func noticesOf(s *fakeSink) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.notices, "\n")
}

// lastStatus returns the last GlobalStatusEvent the sink received.
func lastStatus(t *testing.T, s *fakeSink) settings.GlobalStatusEvent {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) == 0 {
		t.Fatal("no status pushed")
	}
	return s.events[len(s.events)-1]
}

func statusCount(s *fakeSink) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// logged reports whether dev's log holds a message containing text.
func logged(dev *device, text string) bool {
	for _, l := range dev.eng.GetLogs(settings.LogDebug) {
		if strings.Contains(l.Message, text) {
			return true
		}
	}
	return false
}

// storedToken returns the change token dev has committed.
func storedToken(dev *device) string {
	return dev.eng.cache.ChangeToken().StartPageToken
}

// localEdit writes relPath in the vault and reports it, as Obsidian would.
func localEdit(t *testing.T, eng *Engine, vault *fakeVault, relPath, content, kind string) {
	t.Helper()
	now := time.Now().UnixMilli()
	vault.SetFile(relPath, content, now)
	if err := eng.OnVaultEvent(context.Background(), settings.VaultEventPayload{
		Kind: kind, Path: relPath, Size: int64(len(content)), MTimeMs: now,
	}); err != nil {
		t.Fatalf("vault event: %v", err)
	}
}

func driveHasFile(d *fakeDrive, name, content string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.nodes {
		if n.file.Name == name && !n.file.Trashed && string(n.data) == content {
			return true
		}
	}
	return false
}

// driveHasFileAt is driveHasFile by path: relPath's folders are followed from
// the sync root, so a file of the right name in another folder doesn't count.
func driveHasFileAt(d *fakeDrive, relPath, content string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	parent := d.rootID
	parts := strings.Split(relPath, "/")
	for i, name := range parts {
		found := ""
		for id, n := range d.nodes {
			if n.file.Name == name && !n.file.Trashed && n.file.FirstParent() == parent &&
				(i < len(parts)-1 || string(n.data) == content) {
				found = id
				break
			}
		}
		if found == "" {
			return false
		}
		parent = found
	}
	return true
}

// faultyStore wraps a Store and fails PutFile for chosen paths and, when
// set, ResetSyncScope (failReset) or MigrateFilePath (failMigrate).
type faultyStore struct {
	syncstate.Store
	mu          sync.Mutex
	failPut     map[string]bool
	failReset   bool
	failMigrate bool
}

func (s *faultyStore) MigrateFilePath(ctx context.Context, oldPath, newPath string, updated syncstate.FileRecord) error {
	s.mu.Lock()
	fail := s.failMigrate
	s.mu.Unlock()
	if fail {
		return errors.New("injected MigrateFilePath failure")
	}
	return s.Store.MigrateFilePath(ctx, oldPath, newPath, updated)
}

func (s *faultyStore) PutFile(ctx context.Context, rec syncstate.FileRecord) error {
	s.mu.Lock()
	fail := s.failPut[rec.Path]
	s.mu.Unlock()
	if fail {
		return errors.New("injected PutFile failure")
	}
	return s.Store.PutFile(ctx, rec)
}

func (s *faultyStore) ResetSyncScope(ctx context.Context) error {
	s.mu.Lock()
	fail := s.failReset
	s.mu.Unlock()
	if fail {
		return errors.New("injected ResetSyncScope failure")
	}
	return s.Store.ResetSyncScope(ctx)
}
