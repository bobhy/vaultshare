package syncengine

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// feedObservation captures one ChangeItem returned by ListChanges for traffic
// and "impossibly fast" feed-delivery invariant checks.
type feedObservation struct {
	FileID          string
	Version         int64
	HeadRevisionID  string
	HasWriteTime    bool
	WrittenAtOffset time.Duration
	RootAppProps    map[string]string
}

// driveCall records one DrivePort invocation made by a liveClient.
type driveCall struct {
	At              time.Duration
	Client          string
	Op              string
	Target          string
	PageToken       string
	NextPageToken   string
	PatchProps      map[string]*string
	ReturnedVersion int64
	Observations    []feedObservation
	Err             error
}

type trafficLog struct {
	mu    sync.Mutex
	start time.Time
	calls []driveCall
}

func (l *trafficLog) record(c driveCall) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c.At = time.Since(l.start)
	l.calls = append(l.calls, c)
}

func (l *trafficLog) snapshot() []driveCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]driveCall, len(l.calls))
	for i, c := range l.calls {
		cp := c
		cp.PatchProps = clonePatchProps(c.PatchProps)
		if len(c.Observations) > 0 {
			cp.Observations = make([]feedObservation, len(c.Observations))
			for j, o := range c.Observations {
				oc := o
				oc.RootAppProps = maps.Clone(o.RootAppProps)
				cp.Observations[j] = oc
			}
		}
		out[i] = cp
	}
	return out
}

func clonePatchProps(props map[string]*string) map[string]*string {
	if props == nil {
		return nil
	}
	out := make(map[string]*string, len(props))
	for k, v := range props {
		if v == nil {
			out[k] = nil
			continue
		}
		s := *v
		out[k] = &s
	}
	return out
}

var errSimulatedOffline = fmt.Errorf("simulated network offline: %w", gdrive.ErrOffline)

// recordingDrive wraps a shared *fakeDrive for one client, recording every
// DrivePort call and optionally simulating a network cut.
type recordingDrive struct {
	fake    *fakeDrive
	client  string
	log     *trafficLog
	offline atomic.Bool
}

func (r *recordingDrive) checkOffline(op, target string) error {
	if r.offline.Load() {
		r.log.record(driveCall{Client: r.client, Op: op, Target: target, Err: errSimulatedOffline})
		return errSimulatedOffline
	}
	return nil
}

func (r *recordingDrive) FindSyncRoot(ctx context.Context, syncRootFolder string) (gdrive.SyncRootIDs, bool, error) {
	if err := r.checkOffline("FindSyncRoot", syncRootFolder); err != nil {
		return gdrive.SyncRootIDs{}, false, err
	}
	ids, ok, err := r.fake.FindSyncRoot(ctx, syncRootFolder)
	r.log.record(driveCall{Client: r.client, Op: "FindSyncRoot", Target: syncRootFolder, Err: err})
	return ids, ok, err
}

func (r *recordingDrive) EnsureSyncRoot(ctx context.Context, syncRootFolder string) (gdrive.SyncRootIDs, error) {
	if err := r.checkOffline("EnsureSyncRoot", syncRootFolder); err != nil {
		return gdrive.SyncRootIDs{}, err
	}
	ids, err := r.fake.EnsureSyncRoot(ctx, syncRootFolder)
	r.log.record(driveCall{Client: r.client, Op: "EnsureSyncRoot", Target: syncRootFolder, Err: err})
	return ids, err
}

func (r *recordingDrive) ListChildren(ctx context.Context, folderID string) ([]gdrive.DriveFile, []gdrive.DriveFile, error) {
	if err := r.checkOffline("ListChildren", folderID); err != nil {
		return nil, nil, err
	}
	folders, files, err := r.fake.ListChildren(ctx, folderID)
	r.log.record(driveCall{Client: r.client, Op: "ListChildren", Target: folderID, Err: err})
	return folders, files, err
}

func (r *recordingDrive) FindInParents(ctx context.Context, parentIDs []string, name string) ([]gdrive.DriveFile, error) {
	if err := r.checkOffline("FindInParents", name); err != nil {
		return nil, err
	}
	res, err := r.fake.FindInParents(ctx, parentIDs, name)
	r.log.record(driveCall{Client: r.client, Op: "FindInParents", Target: name, Err: err})
	return res, err
}

func (r *recordingDrive) GetFileMeta(ctx context.Context, fileID string) (gdrive.DriveFile, bool, error) {
	if err := r.checkOffline("GetFileMeta", fileID); err != nil {
		return gdrive.DriveFile{}, false, err
	}
	df, ok, err := r.fake.GetFileMeta(ctx, fileID)
	r.log.record(driveCall{Client: r.client, Op: "GetFileMeta", Target: fileID, ReturnedVersion: df.Version, Err: err})
	return df, ok, err
}

func (r *recordingDrive) DownloadFile(ctx context.Context, fileID string) ([]byte, error) {
	if err := r.checkOffline("DownloadFile", fileID); err != nil {
		return nil, err
	}
	data, err := r.fake.DownloadFile(ctx, fileID)
	r.log.record(driveCall{Client: r.client, Op: "DownloadFile", Target: fileID, Err: err})
	return data, err
}

func (r *recordingDrive) DownloadRevision(ctx context.Context, fileID, revisionID string) ([]byte, bool, error) {
	if err := r.checkOffline("DownloadRevision", fileID); err != nil {
		return nil, false, err
	}
	data, ok, err := r.fake.DownloadRevision(ctx, fileID, revisionID)
	r.log.record(driveCall{Client: r.client, Op: "DownloadRevision", Target: fileID, Err: err})
	return data, ok, err
}

func (r *recordingDrive) CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	if err := r.checkOffline("CreateFile", name); err != nil {
		return gdrive.DriveFile{}, err
	}
	df, err := r.fake.CreateFile(ctx, parentID, name, mimeType, mtimeMs, data, stamp)
	r.log.record(driveCall{Client: r.client, Op: "CreateFile", Target: name, ReturnedVersion: df.Version, Err: err})
	return df, err
}

func (r *recordingDrive) UpdateFile(ctx context.Context, fileID, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	if err := r.checkOffline("UpdateFile", fileID); err != nil {
		return gdrive.DriveFile{}, err
	}
	df, err := r.fake.UpdateFile(ctx, fileID, mimeType, mtimeMs, data, stamp)
	r.log.record(driveCall{Client: r.client, Op: "UpdateFile", Target: fileID, ReturnedVersion: df.Version, Err: err})
	return df, err
}

func (r *recordingDrive) MoveRenameFile(ctx context.Context, fileID, newParentID, oldParentID, newName string) (gdrive.DriveFile, error) {
	if err := r.checkOffline("MoveRenameFile", newName); err != nil {
		return gdrive.DriveFile{}, err
	}
	df, err := r.fake.MoveRenameFile(ctx, fileID, newParentID, oldParentID, newName)
	r.log.record(driveCall{Client: r.client, Op: "MoveRenameFile", Target: newName, ReturnedVersion: df.Version, Err: err})
	return df, err
}

func (r *recordingDrive) TrashFile(ctx context.Context, fileID string, stamp syncstate.Stamp) error {
	if err := r.checkOffline("TrashFile", fileID); err != nil {
		return err
	}
	err := r.fake.TrashFile(ctx, fileID, stamp)
	r.log.record(driveCall{Client: r.client, Op: "TrashFile", Target: fileID, Err: err})
	return err
}

func (r *recordingDrive) UntrashFile(ctx context.Context, fileID string) (gdrive.DriveFile, error) {
	if err := r.checkOffline("UntrashFile", fileID); err != nil {
		return gdrive.DriveFile{}, err
	}
	df, err := r.fake.UntrashFile(ctx, fileID)
	r.log.record(driveCall{Client: r.client, Op: "UntrashFile", Target: fileID, ReturnedVersion: df.Version, Err: err})
	return df, err
}

func (r *recordingDrive) PatchAppProperties(ctx context.Context, fileID string, props map[string]*string) (gdrive.DriveFile, error) {
	if err := r.checkOffline("PatchAppProperties", fileID); err != nil {
		return gdrive.DriveFile{}, err
	}
	df, err := r.fake.PatchAppProperties(ctx, fileID, props)
	r.log.record(driveCall{
		Client:          r.client,
		Op:              "PatchAppProperties",
		Target:          fileID,
		PatchProps:      clonePatchProps(props),
		ReturnedVersion: df.Version,
		Err:             err,
	})
	return df, err
}

func (r *recordingDrive) ServerClockOffset() time.Duration {
	return r.fake.ServerClockOffset()
}

func (r *recordingDrive) AccountID(ctx context.Context) (string, error) {
	if err := r.checkOffline("AccountID", ""); err != nil {
		return "", err
	}
	id, err := r.fake.AccountID(ctx)
	r.log.record(driveCall{Client: r.client, Op: "AccountID", Err: err})
	return id, err
}

func (r *recordingDrive) EnsureFolderPath(ctx context.Context, rootID, relDir string) (string, []syncstate.FolderRecord, error) {
	if err := r.checkOffline("EnsureFolderPath", relDir); err != nil {
		return "", nil, err
	}
	id, recs, err := r.fake.EnsureFolderPath(ctx, rootID, relDir)
	r.log.record(driveCall{Client: r.client, Op: "EnsureFolderPath", Target: relDir, Err: err})
	return id, recs, err
}

func (r *recordingDrive) GetStartPageToken(ctx context.Context) (string, error) {
	if err := r.checkOffline("GetStartPageToken", ""); err != nil {
		return "", err
	}
	tok, err := r.fake.GetStartPageToken(ctx)
	r.log.record(driveCall{Client: r.client, Op: "GetStartPageToken", PageToken: tok, Err: err})
	return tok, err
}

func (r *recordingDrive) ListChanges(ctx context.Context, pageToken string) (gdrive.ChangePage, error) {
	if err := r.checkOffline("ListChanges", ""); err != nil {
		return gdrive.ChangePage{}, err
	}
	page, err := r.fake.ListChanges(ctx, pageToken)
	var obs []feedObservation
	if err == nil && len(page.Changes) > 0 {
		obs = make([]feedObservation, 0, len(page.Changes))
		for _, ch := range page.Changes {
			o := feedObservation{FileID: ch.FileID}
			if ch.File != nil {
				o.Version = ch.File.Version
				o.HeadRevisionID = ch.File.HeadRevisionID
				if wt := r.fake.feedEntryWriteTime(ch.FileID, ch.File.Version, ch.File.HeadRevisionID); !wt.IsZero() {
					o.HasWriteTime = true
					o.WrittenAtOffset = wt.Sub(r.log.start)
				}
				if ch.FileID == r.fake.rootID {
					o.RootAppProps = maps.Clone(ch.File.AppProperties)
				}
			}
			obs = append(obs, o)
		}
	}
	r.log.record(driveCall{
		Client:        r.client,
		Op:            "ListChanges",
		PageToken:     pageToken,
		NextPageToken: page.NextPageToken,
		Observations:  obs,
		Err:           err,
	})
	return page, err
}

// testFeedDelay deterministically selects a realistic Drive feed propagation
// delay in [1500ms, 3000ms] (100ms steps) derived from t.Name().
func testFeedDelay(t *testing.T) time.Duration {
	t.Helper()
	h := fnv.New64a()
	_, _ = h.Write([]byte(t.Name()))
	rng := rand.New(rand.NewPCG(h.Sum64(), 0x9e3779b97f4a7c15))
	delay := 1500*time.Millisecond + time.Duration(rng.IntN(16))*100*time.Millisecond
	t.Logf("feedDelay=%v", delay)
	return delay
}

type liveClientSpec struct {
	Name                 string
	PreSyncWithDrive     bool
	LocalFiles           map[string]string
	Visible              bool
	SkipReportVisibility bool
	UserActive           *bool
	OpenViews            []string
	Paused               bool
	Offline              bool
	NeedsLogin           bool
}

type liveHarnessOpts struct {
	FeedDelay              time.Duration
	ZeroFeedDelay          bool
	SeedDrive              map[string]string
	Clients                []liveClientSpec
	Settings               *settings.PluginSettings
	SkipAutoInvariantCheck bool
}

type liveClient struct {
	name        string
	eng         *Engine
	vault       *fakeVault
	drive       *recordingDrive
	auth        *fakeAuth
	sink        *fakeSink
	store       syncstate.Store
	cfg         settings.PluginSettings
	selfKey     string
	eventCancel context.CancelFunc
}

type liveHarness struct {
	t           *testing.T
	ctx         context.Context
	start       time.Time
	feedDelay   time.Duration
	cfg         settings.PluginSettings
	drive       *fakeDrive
	log         *trafficLog
	clients     []*liveClient
	exemptMu    sync.Mutex
	exemptPolls map[string][]time.Duration
	restarts    map[string][]time.Duration
}

// newLiveHarness must be called inside synctest.Test so all timers, Drive feed
// latency, and Engine goroutines share the virtual clock.
func newLiveHarness(t *testing.T, opts liveHarnessOpts) *liveHarness {
	t.Helper()
	delay := opts.FeedDelay
	if opts.ZeroFeedDelay {
		delay = 0
	} else if delay == 0 {
		delay = testFeedDelay(t)
	}

	d := newFakeDrive()
	d.recordFeed = true
	now := time.Now()
	d.feedNow = time.Now

	// Seed Drive before enabling feedDelay so initial state is immediately visible at t=0.
	seededFolders, seededFiles := seedDriveTree(d, opts.SeedDrive, now.UnixMilli())

	if delay > 0 {
		d.SetFeedDelay(delay, time.Now)
	}

	h := &liveHarness{
		t:           t,
		ctx:         context.Background(),
		start:       now,
		feedDelay:   delay,
		drive:       d,
		log:         &trafficLog{start: now},
		exemptPolls: make(map[string][]time.Duration),
		restarts:    make(map[string][]time.Duration),
	}

	cfg := settings.DefaultSettings()
	if opts.Settings != nil {
		cfg = *opts.Settings
	}
	h.cfg = cfg

	specs := opts.Clients
	if specs == nil {
		specs = []liveClientSpec{
			{Name: "A", PreSyncWithDrive: true, Visible: true},
			{Name: "B", PreSyncWithDrive: true, Visible: true},
			{Name: "C", PreSyncWithDrive: true, Visible: true},
		}
	}

	initialToken, _ := d.GetStartPageToken(h.ctx)

	for _, sp := range specs {
		c := h.addClient(sp, cfg, seededFolders, seededFiles, initialToken)
		h.clients = append(h.clients, c)
	}

	if !opts.SkipAutoInvariantCheck {
		t.Cleanup(func() {
			h.AssertTrafficInvariants()
		})
	}
	synctest.Wait()
	return h
}

func seedDriveTree(d *fakeDrive, files map[string]string, mtimeMs int64) ([]syncstate.FolderRecord, map[string]gdrive.DriveFile) {
	if len(files) == 0 {
		return nil, nil
	}
	folderIDs := map[string]string{"": d.rootID}
	var folders []syncstate.FolderRecord

	var ensureDir func(relDir string) string
	ensureDir = func(relDir string) string {
		relDir = strings.Trim(path.Clean(relDir), "./")
		if relDir == "" {
			return d.rootID
		}
		if id, ok := folderIDs[relDir]; ok {
			return id
		}
		parent := ""
		if idx := strings.LastIndex(relDir, "/"); idx >= 0 {
			parent = relDir[:idx]
		}
		parentID := ensureDir(parent)
		name := path.Base(relDir)
		df := d.SeedFolder(parentID, name)
		folderIDs[relDir] = df.ID
		folders = append(folders, syncstate.FolderRecord{
			DriveFolderID: df.ID,
			ParentID:      parentID,
			Name:          name,
			Path:          relDir,
			ModifiedTime:  df.ModifiedTime,
		})
		return df.ID
	}

	seeded := make(map[string]gdrive.DriveFile, len(files))
	for _, relPath := range slices.Sorted(maps.Keys(files)) {
		norm := normalizeRelPath(relPath)
		dir := ""
		if idx := strings.LastIndex(norm, "/"); idx >= 0 {
			dir = norm[:idx]
		}
		parentID := ensureDir(dir)
		name := path.Base(norm)
		df := d.SeedFile(parentID, name, files[relPath], mtimeMs, "")
		seeded[norm] = df
	}
	return folders, seeded
}

func (h *liveHarness) addClient(
	sp liveClientSpec,
	cfg settings.PluginSettings,
	seededFolders []syncstate.FolderRecord,
	seededFiles map[string]gdrive.DriveFile,
	initialToken string,
) *liveClient {
	h.t.Helper()
	vault := newFakeVault()
	recDrive := &recordingDrive{fake: h.drive, client: sp.Name, log: h.log}
	if sp.Offline {
		recDrive.offline.Store(true)
	}
	authTok := "refresh-tok-" + sp.Name
	if sp.NeedsLogin {
		authTok = ""
	}
	auth := &fakeAuth{token: authTok}
	sink := &fakeSink{}
	store := syncstate.NewMemoryStore()

	nowMs := h.start.UnixMilli()
	if sp.PreSyncWithDrive {
		if err := store.PutMeta(h.ctx, syncstate.MetaKeySyncRoot, syncstate.SyncRootMeta{
			VaultShareFolderID: h.drive.vaultShareID,
			RootFolderID:       h.drive.rootID,
			RootFolderName:     harnessVaultName,
		}); err != nil {
			h.t.Fatalf("%s: seed syncRoot: %v", sp.Name, err)
		}
		if err := store.PutMeta(h.ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{
			PermissionID: h.drive.accountID,
		}); err != nil {
			h.t.Fatalf("%s: seed driveAccount: %v", sp.Name, err)
		}
		if err := store.PutMeta(h.ctx, syncstate.MetaKeySession, syncstate.SessionMeta{
			State:             syncstate.SessionStateDone,
			Policy:            syncstate.InitialPolicyMerge,
			StartedAtMs:       nowMs,
			LastCompletedAtMs: nowMs,
		}); err != nil {
			h.t.Fatalf("%s: seed session: %v", sp.Name, err)
		}
		if err := store.PutMeta(h.ctx, syncstate.MetaKeyChangeToken, syncstate.ChangeTokenMeta{
			StartPageToken: initialToken,
			UpdatedAtMs:    nowMs,
		}); err != nil {
			h.t.Fatalf("%s: seed changeToken: %v", sp.Name, err)
		}
		if len(seededFolders) > 0 {
			if err := store.PutFolders(h.ctx, seededFolders); err != nil {
				h.t.Fatalf("%s: seed folders: %v", sp.Name, err)
			}
		}
		for _, relPath := range slices.Sorted(maps.Keys(seededFiles)) {
			df := seededFiles[relPath]
			h.drive.mu.Lock()
			data := slices.Clone(h.drive.nodes[df.ID].data)
			h.drive.mu.Unlock()
			vault.SetFile(relPath, string(data), nowMs)
			md5Sum := md5.Sum(data)
			shaSum := sha256.Sum256(data)
			md5Hex := hex.EncodeToString(md5Sum[:])
			shaHex := hex.EncodeToString(shaSum[:])
			rec := syncstate.FileRecord{
				Path:     relPath,
				MimeType: df.MimeType,
				Local: &syncstate.LocalFileState{
					Size:    int64(len(data)),
					MtimeMs: nowMs,
					MD5:     md5Hex,
					SHA256:  shaHex,
				},
				LastSynced: &syncstate.SyncedBaseline{
					DriveFileID:          df.ID,
					LastSyncedRevisionID: df.HeadRevisionID,
					MD5:                  md5Hex,
					SHA256:               shaHex,
					Size:                 int64(len(data)),
					LocalMtimeMs:         nowMs,
					DriveModifiedTime:    df.ModifiedTime,
					SyncedAtMs:           nowMs,
				},
				UpdatedAtMs: nowMs,
			}
			syncstate.NormalizeFileRecord(&rec)
			if err := store.PutFile(h.ctx, rec); err != nil {
				h.t.Fatalf("%s: seed file %s: %v", sp.Name, relPath, err)
			}
		}
	}
	if sp.Paused {
		if err := store.PutMeta(h.ctx, syncstate.MetaKeyEngineState, syncstate.EngineStateMeta{Paused: true}); err != nil {
			h.t.Fatalf("%s: seed paused: %v", sp.Name, err)
		}
	}
	for _, relPath := range slices.Sorted(maps.Keys(sp.LocalFiles)) {
		vault.SetFile(relPath, sp.LocalFiles[relPath], nowMs+1)
	}

	eng := NewEngine(EngineDeps{
		Vault:       vault,
		Drive:       recDrive,
		Auth:        auth,
		Store:       store,
		Sink:        sink,
		Now:         time.Now,
		WorkerCount: 1,
	})
	h.t.Cleanup(eng.Close)

	if err := eng.Start(h.ctx, cfg, harnessVaultName, true); err != nil {
		h.t.Fatalf("%s: Start: %v", sp.Name, err)
	}
	c := &liveClient{
		name:    sp.Name,
		eng:     eng,
		vault:   vault,
		drive:   recDrive,
		auth:    auth,
		sink:    sink,
		store:   store,
		cfg:     cfg,
		selfKey: presenceKey(eng.cache.ClientID().ID),
	}
	h.bindRenameEcho(c)
	h.MarkGatePollExempt(c)

	if len(sp.OpenViews) > 0 {
		eng.SetOpenPaths(sp.OpenViews, sp.OpenViews[0])
	}
	if sp.UserActive != nil && !*sp.UserActive {
		eng.SetUserActive(false)
	}
	if !sp.SkipReportVisibility {
		eng.SetVisible(sp.Visible)
	}
	return c
}

// bindRenameEcho wires fakeVault.onRename to asynchronously deliver a rename
// VaultEvent to c's current engine (mimicking Obsidian's vault.on('rename') so
// Drive-mirrored renames consume their wildcard local echo naturally).
func (h *liveHarness) bindRenameEcho(c *liveClient) {
	if c.eventCancel != nil {
		c.eventCancel()
	}
	evCtx, cancel := context.WithCancel(h.ctx)
	c.eventCancel = cancel
	h.t.Cleanup(cancel)
	eng := c.eng
	c.vault.mu.Lock()
	c.vault.onRename = func(oldPath, newPath string, mtimeMs int64) {
		go func() {
			select {
			case <-time.After(time.Millisecond):
				_ = eng.OnVaultEvent(evCtx, settings.VaultEventPayload{
					Kind:    "rename",
					OldPath: oldPath,
					Path:    newPath,
					MTimeMs: mtimeMs,
				})
			case <-evCtx.Done():
			}
		}()
	}
	c.vault.mu.Unlock()
}

// AddClient dynamically joins a client (typically a fresh late-joining client
// with PreSyncWithDrive == false) while existing clients are already running.
func (h *liveHarness) AddClient(sp liveClientSpec) *liveClient {
	h.t.Helper()
	initialToken, _ := h.drive.GetStartPageToken(h.ctx)
	c := h.addClient(sp, h.cfg, nil, nil, initialToken)
	h.clients = append(h.clients, c)
	synctest.Wait()
	return c
}

// ConfirmInitialSync exempts the gate-opening poll and confirms c's initial sync policy.
func (h *liveHarness) ConfirmInitialSync(c *liveClient, req settings.ConfirmInitialSyncRequest) error {
	h.MarkGatePollExempt(c)
	err := c.eng.ConfirmInitialSync(h.ctx, req)
	synctest.Wait()
	return err
}

// RenameFolder renames every file under oldDir/ to newDir/ in c's vault and
// emits a single folder rename VaultEvent.
func (h *liveHarness) RenameFolder(c *liveClient, oldDir, newDir string) {
	h.t.Helper()
	oldPrefix := normalizeRelPath(oldDir) + "/"
	newPrefix := normalizeRelPath(newDir) + "/"
	c.vault.mu.Lock()
	var targets []string
	for p := range c.vault.files {
		if strings.HasPrefix(p, oldPrefix) {
			targets = append(targets, p)
		}
	}
	c.vault.mu.Unlock()
	sort.Strings(targets)
	for _, p := range targets {
		np := newPrefix + strings.TrimPrefix(p, oldPrefix)
		if err := c.vault.RenameQuiet(p, np); err != nil {
			h.t.Fatalf("%s: RenameFolder %s -> %s: %v", c.name, p, np, err)
		}
	}
	if err := c.eng.OnVaultEvent(h.ctx, settings.VaultEventPayload{
		Kind:     "rename",
		OldPath:  oldDir,
		Path:     newDir,
		IsFolder: true,
	}); err != nil {
		h.t.Fatalf("%s: OnVaultEvent folder rename(%s -> %s): %v", c.name, oldDir, newDir, err)
	}
	synctest.Wait()
}

func (h *liveHarness) Client(name string) *liveClient {
	h.t.Helper()
	for _, c := range h.clients {
		if c.name == name {
			return c
		}
	}
	h.t.Fatalf("no client named %q", name)
	return nil
}

func (h *liveHarness) Now() time.Duration {
	return time.Since(h.start)
}

func (h *liveHarness) Advance(d time.Duration) {
	if d > 0 {
		time.Sleep(d)
	}
	synctest.Wait()
}

func (h *liveHarness) nextMtimeMs(c *liveClient) int64 {
	nowMs := time.Now().UnixMilli()
	c.vault.mu.Lock()
	defer c.vault.mu.Unlock()
	if nowMs <= c.vault.nowMs {
		nowMs = c.vault.nowMs + 1
	}
	c.vault.nowMs = nowMs
	return nowMs
}

func (h *liveHarness) Edit(c *liveClient, relPath, content string) {
	h.t.Helper()
	_, existed, _ := c.vault.Stat(h.ctx, relPath)
	mtime := h.nextMtimeMs(c)
	c.vault.SetFile(relPath, content, mtime)
	kind := "modify"
	if !existed {
		kind = "create"
	}
	if err := c.eng.OnVaultEvent(h.ctx, settings.VaultEventPayload{
		Kind:    kind,
		Path:    relPath,
		Size:    int64(len(content)),
		MTimeMs: mtime,
	}); err != nil {
		h.t.Fatalf("%s: Edit(%s): %v", c.name, relPath, err)
	}
	synctest.Wait()
}

func (h *liveHarness) Delete(c *liveClient, relPath string) {
	h.t.Helper()
	if err := c.vault.Trash(h.ctx, relPath); err != nil {
		h.t.Fatalf("%s: Delete(%s): %v", c.name, relPath, err)
	}
	if err := c.eng.OnVaultEvent(h.ctx, settings.VaultEventPayload{Kind: "delete", Path: relPath}); err != nil {
		h.t.Fatalf("%s: OnVaultEvent delete(%s): %v", c.name, relPath, err)
	}
	synctest.Wait()
}

func (h *liveHarness) Rename(c *liveClient, oldPath, newPath string) {
	h.t.Helper()
	if err := c.vault.RenameQuiet(oldPath, newPath); err != nil {
		h.t.Fatalf("%s: Rename(%s -> %s): %v", c.name, oldPath, newPath, err)
	}
	if err := c.eng.OnVaultEvent(h.ctx, settings.VaultEventPayload{Kind: "rename", OldPath: oldPath, Path: newPath}); err != nil {
		h.t.Fatalf("%s: OnVaultEvent rename(%s -> %s): %v", c.name, oldPath, newPath, err)
	}
	synctest.Wait()
}

func (h *liveHarness) SetVisible(c *liveClient, visible bool) {
	c.eng.SetVisible(visible)
	synctest.Wait()
}

func (h *liveHarness) SetUserActive(c *liveClient, active bool) {
	c.eng.SetUserActive(active)
	synctest.Wait()
}

func (h *liveHarness) SetOpenViews(c *liveClient, paths ...string) {
	active := ""
	if len(paths) > 0 {
		active = paths[0]
	}
	c.eng.SetOpenPaths(paths, active)
	synctest.Wait()
}

func (h *liveHarness) TriggerEvent(c *liveClient, reason, relPath string) {
	c.eng.TriggerEventSync(h.ctx, reason, relPath)
	synctest.Wait()
}

func (h *liveHarness) FlushPending(c *liveClient, poll bool) settings.FlushResult {
	res := c.eng.FlushPending(h.ctx, poll)
	synctest.Wait()
	return res
}

func (h *liveHarness) SetPaused(c *liveClient, paused bool) {
	h.t.Helper()
	if paused {
		if err := c.eng.Pause(h.ctx); err != nil {
			h.t.Fatalf("%s: Pause: %v", c.name, err)
		}
	} else {
		h.MarkGatePollExempt(c)
		if err := c.eng.Resume(h.ctx); err != nil {
			h.t.Fatalf("%s: Resume: %v", c.name, err)
		}
	}
	synctest.Wait()
}

func (h *liveHarness) CutNetwork(c *liveClient) {
	c.drive.offline.Store(true)
	synctest.Wait()
}

func (h *liveHarness) RestoreNetwork(c *liveClient) {
	c.drive.offline.Store(false)
	synctest.Wait()
}

// Restart closes c's current Engine and boots a fresh Engine backed by the
// same vault, drive, auth, sink, and store (simulating an Obsidian restart).
func (h *liveHarness) Restart(c *liveClient, visible bool) {
	h.t.Helper()
	if c.eventCancel != nil {
		c.eventCancel()
	}
	c.eng.Close()
	newEng := NewEngine(EngineDeps{
		Vault:       c.vault,
		Drive:       c.drive,
		Auth:        c.auth,
		Store:       c.store,
		Sink:        c.sink,
		Now:         time.Now,
		WorkerCount: 1,
	})
	h.t.Cleanup(newEng.Close)
	c.eng = newEng
	h.bindRenameEcho(c)
	h.MarkSessionReset(c)
	h.MarkGatePollExempt(c)
	if err := newEng.Start(h.ctx, c.cfg, harnessVaultName, true); err != nil {
		h.t.Fatalf("%s: Restart Start: %v", c.name, err)
	}
	c.selfKey = presenceKey(newEng.cache.ClientID().ID)
	newEng.SetVisible(visible)
	synctest.Wait()
}

// ReturnToForeground marks c visible and, on longAbsence, runs StartupLocalDiff
// and closes the drain gate before polling.
func (h *liveHarness) ReturnToForeground(c *liveClient, longAbsence bool) {
	if longAbsence {
		h.MarkGatePollExempt(c)
	}
	c.eng.ReturnToForeground(h.ctx, longAbsence)
	synctest.Wait()
}

// SetRefreshToken updates c's OAuth token (exempting the gate-opening poll and
// presence reset when an account change resets sync scope).
func (h *liveHarness) SetRefreshToken(c *liveClient, token string) error {
	h.MarkGatePollExempt(c)
	h.MarkSessionReset(c)
	err := c.eng.SetRefreshToken(h.ctx, token)
	synctest.Wait()
	return err
}

// MarkSessionReset records a process restart or scope reset boundary so
// checkTrafficInvariants resets per-session spacing trackers for c.
func (h *liveHarness) MarkSessionReset(c *liveClient) {
	h.exemptMu.Lock()
	defer h.exemptMu.Unlock()
	h.restarts[c.name] = append(h.restarts[c.name], h.Now())
}

// MarkGatePollExempt records the current time so a legitimate gate-opening poll
// (startup, resume, or longAbsence) is exempt from minPollSpacing checks.
func (h *liveHarness) MarkGatePollExempt(c *liveClient) {
	h.exemptMu.Lock()
	defer h.exemptMu.Unlock()
	h.exemptPolls[c.name] = append(h.exemptPolls[c.name], h.Now())
}

func (h *liveHarness) Traffic(client, op string) []driveCall {
	return h.TrafficSince(0, client, op)
}

func (h *liveHarness) TrafficSince(since time.Duration, client, op string) []driveCall {
	all := h.log.snapshot()
	var out []driveCall
	for _, c := range all {
		if c.At < since {
			continue
		}
		if client != "" && c.Client != client {
			continue
		}
		if op != "" && c.Op != op {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (h *liveHarness) Count(client, op string) int {
	return len(h.Traffic(client, op))
}

func (h *liveHarness) CountSince(since time.Duration, client, op string) int {
	return len(h.TrafficSince(since, client, op))
}

func (h *liveHarness) AssertVaultFile(c *liveClient, relPath, want string) {
	h.t.Helper()
	got, ok := c.vault.GetText(relPath)
	if !ok || got != want {
		h.t.Fatalf("t=%v %s vault %s: ok=%v got=%q want=%q", h.Now(), c.name, relPath, ok, got, want)
	}
}

func (h *liveHarness) AssertVaultMissing(c *liveClient, relPath string) {
	h.t.Helper()
	if got, ok := c.vault.GetText(relPath); ok {
		h.t.Fatalf("t=%v %s vault %s: expected missing, got %q", h.Now(), c.name, relPath, got)
	}
}

func (h *liveHarness) AssertDriveFile(relPath, want string) {
	h.t.Helper()
	files, _ := h.drive.LiveTree()
	got, ok := files[relPath]
	if !ok || got != want {
		h.t.Fatalf("t=%v Drive %s: ok=%v got=%q want=%q", h.Now(), relPath, ok, got, want)
	}
}

func (h *liveHarness) AssertDriveMissing(relPath string) {
	h.t.Helper()
	files, _ := h.drive.LiveTree()
	if got, ok := files[relPath]; ok {
		h.t.Fatalf("t=%v Drive %s: expected missing, got %q", h.Now(), relPath, got)
	}
}

func (h *liveHarness) AssertTier(c *liveClient, wantMode string, wantPollSec, wantQuietSec, wantStreamSec int) {
	h.t.Helper()
	snap := c.eng.GetStatusSnapshot().Presence
	if snap.PeerMode != wantMode ||
		snap.PollIntervalSec != wantPollSec ||
		snap.QuietDelaySec != wantQuietSec ||
		snap.StreamCapSec != wantStreamSec {
		h.t.Fatalf("t=%v %s tier=%+v, want mode=%s (%d/%d/%d)",
			h.Now(), c.name, snap, wantMode, wantPollSec, wantQuietSec, wantStreamSec)
	}
}

func (h *liveHarness) AssertConverged(keep ...string) {
	h.t.Helper()
	driveFiles, dups := h.drive.LiveTree()
	cfgDir := newFakeVault().cfgDir
	maps.DeleteFunc(driveFiles, func(p, _ string) bool { return isExcludedPath(p, cfgDir) })
	dups = slices.DeleteFunc(dups, func(p string) bool { return isExcludedPath(p, cfgDir) })
	if len(dups) > 0 {
		h.t.Errorf("t=%v Drive has duplicate live paths: %v", h.Now(), dups)
	}
	for _, c := range h.clients {
		if c.drive.offline.Load() || c.eng.holds().blocked() {
			continue
		}
		if !c.eng.GetStatusSnapshot().Presence.LocalActive {
			continue
		}
		c.vault.mu.Lock()
		got := make(map[string]string, len(c.vault.files))
		for p, e := range c.vault.files {
			if !isExcludedPath(p, c.vault.cfgDir) {
				got[p] = string(e.data)
			}
		}
		c.vault.mu.Unlock()
		if !maps.Equal(got, driveFiles) {
			h.t.Errorf("t=%v %s vault differs from Drive:\n%s", h.Now(), c.name, describeDiff(got, driveFiles))
		}
		if conflicts := c.eng.ListConflicts(); len(conflicts) > 0 {
			h.t.Errorf("t=%v %s has unexpected conflicts: %+v", h.Now(), c.name, conflicts)
		}
	}
	for _, want := range keep {
		found := false
		for _, content := range driveFiles {
			if strings.Contains(content, want) {
				found = true
				break
			}
		}
		if !found {
			h.t.Errorf("t=%v content lost: no Drive file contains %q", h.Now(), want)
		}
	}
}

func (h *liveHarness) rootAppProps() map[string]string {
	meta, _, _ := h.drive.GetFileMeta(h.ctx, h.drive.rootID)
	return maps.Clone(meta.AppProperties)
}

func (h *liveHarness) AssertNotBefore(label string, pred func() bool, earliest time.Duration) {
	h.t.Helper()
	if err := checkNotBefore(pred(), h.Now(), earliest, label); err != nil {
		h.t.Fatal(err)
	}
}

func checkNotBefore(condTrue bool, now, earliest time.Duration, label string) error {
	if condTrue && now < earliest {
		return fmt.Errorf("impossibly fast %s: true at t=%v, earliest allowed=%v", label, now, earliest)
	}
	return nil
}

func (h *liveHarness) AssertTrafficInvariants() {
	h.t.Helper()
	selfKeys := make(map[string]string, len(h.clients))
	for _, c := range h.clients {
		selfKeys[c.name] = c.selfKey
	}
	h.exemptMu.Lock()
	exempt := maps.Clone(h.exemptPolls)
	restarts := maps.Clone(h.restarts)
	h.exemptMu.Unlock()
	for _, problem := range checkTrafficInvariantsWithResets(h.log.snapshot(), h.feedDelay, selfKeys, exempt, restarts) {
		h.t.Error(problem)
	}
}

// checkTrafficInvariants checks all recorded Drive traffic against physical and
// protocol lower bounds:
//  1. Feed entries must not arrive earlier than feedDelay after write time.
//  2. Non-paginated, non-exempt consecutive ListChanges calls by one client
//     must be spaced at least minPollSpacing (5s) apart.
//  3. Consecutive active self-presence PatchAppProperties calls by one client
//     (with no intervening nil clear or observed clobber) must be spaced at
//     least tViewDebounce (10s) when view hashes change, and at least
//     tRenew-1s when view hashes are unchanged (no spurious no-op PATCHes).
func checkTrafficInvariants(
	calls []driveCall,
	feedDelay time.Duration,
	selfKeys map[string]string,
	exemptPolls map[string][]time.Duration,
) []string {
	return checkTrafficInvariantsWithResets(calls, feedDelay, selfKeys, exemptPolls, nil)
}

func checkTrafficInvariantsWithResets(
	calls []driveCall,
	feedDelay time.Duration,
	selfKeys map[string]string,
	exemptPolls map[string][]time.Duration,
	restarts map[string][]time.Duration,
) []string {
	var problems []string
	lastPoll := make(map[string]driveCall)
	hasLastPoll := make(map[string]bool)

	type patchRec struct {
		at     time.Duration
		hashes string
		ver    int64
	}
	lastActivePatch := make(map[string]patchRec)
	hasLastActivePatch := make(map[string]bool)
	sawClobber := make(map[string]bool)
	hasResetBetween := func(client string, prev, curr time.Duration) bool {
		for _, r := range restarts[client] {
			if r >= prev && r <= curr {
				return true
			}
		}
		return false
	}

	isExemptPoll := func(client string, at time.Duration) bool {
		for _, ex := range exemptPolls[client] {
			if at >= ex && at-ex <= time.Second {
				return true
			}
		}
		return false
	}

	// Copy and sort stably by timestamp so multi-client interleaving is deterministic.
	sorted := slices.Clone(calls)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At < sorted[j].At })

	for _, call := range sorted {
		if call.Err != nil && errors.Is(call.Err, gdrive.ErrOffline) {
			delete(hasLastActivePatch, call.Client)
			delete(lastActivePatch, call.Client)
			delete(sawClobber, call.Client)
			continue
		}
		switch call.Op {
		case "ListChanges":
			if call.Err == nil && feedDelay > 0 {
				for _, obs := range call.Observations {
					if obs.HasWriteTime {
						age := call.At - obs.WrittenAtOffset
						if age < feedDelay {
							problems = append(problems, fmt.Sprintf(
								"impossibly fast feed delivery to %s at t=%v: file=%s v%d written at %v (age=%v < feedDelay=%v)",
								call.Client, call.At, obs.FileID, obs.Version, obs.WrittenAtOffset, age, feedDelay,
							))
						}
					}
					if key := selfKeys[call.Client]; key != "" && obs.RootAppProps != nil && hasLastActivePatch[call.Client] {
						prev := lastActivePatch[call.Client]
						if obs.Version > prev.ver {
							if _, present := obs.RootAppProps[key]; !present {
								sawClobber[call.Client] = true
							}
						}
					}
				}
			}
			if hasLastPoll[call.Client] {
				pc := lastPoll[call.Client]
				isContinuation := pc.NextPageToken != "" && call.PageToken == pc.NextPageToken
				if !hasResetBetween(call.Client, pc.At, call.At) && !isContinuation && !isExemptPoll(call.Client, call.At) {
					gap := call.At - pc.At
					if gap < minPollSpacing {
						problems = append(problems, fmt.Sprintf(
							"impossibly fast poll by %s: gap=%v (< minPollSpacing=%v) between t=%v and t=%v",
							call.Client, gap, minPollSpacing, pc.At, call.At,
						))
					}
				}
			}
			lastPoll[call.Client] = call
			hasLastPoll[call.Client] = true

		case "PatchAppProperties":
			if call.Err != nil {
				continue
			}
			key := selfKeys[call.Client]
			if key == "" {
				continue
			}
			valPtr, hasSelf := call.PatchProps[key]
			if !hasSelf {
				continue
			}
			if valPtr == nil {
				delete(hasLastActivePatch, call.Client)
				delete(lastActivePatch, call.Client)
				delete(sawClobber, call.Client)
				continue
			}
			_, hashes, ok := parsePresenceValue(*valPtr)
			if !ok {
				continue
			}
			hashStr := strings.Join(hashes, "")
			if hasLastActivePatch[call.Client] {
				prev := lastActivePatch[call.Client]
				if hasResetBetween(call.Client, prev.at, call.At) {
					delete(sawClobber, call.Client)
				} else {
					gap := call.At - prev.at
					if sawClobber[call.Client] {
						if gap < clobberJitterLo {
							problems = append(problems, fmt.Sprintf(
								"impossibly fast clobber re-PATCH by %s: gap=%v (< clobberJitterLo=%v) at t=%v",
								call.Client, gap, clobberJitterLo, call.At,
							))
						}
						delete(sawClobber, call.Client)
					} else if hashStr != prev.hashes {
						if gap < tViewDebounce {
							problems = append(problems, fmt.Sprintf(
								"impossibly fast view-change PATCH by %s: gap=%v (< tViewDebounce=%v) between t=%v and t=%v",
								call.Client, gap, tViewDebounce, prev.at, call.At,
							))
						}
					} else {
						if gap < tRenew-time.Second {
							problems = append(problems, fmt.Sprintf(
								"redundant no-op presence PATCH by %s: gap=%v (< tRenew-1s=%v) between t=%v and t=%v",
								call.Client, gap, tRenew-time.Second, prev.at, call.At,
							))
						}
					}
				}
			}
			lastActivePatch[call.Client] = patchRec{at: call.At, hashes: hashStr, ver: call.ReturnedVersion}
			hasLastActivePatch[call.Client] = true
		}
	}
	return problems
}
