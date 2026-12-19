package syncengine

// Multi-engine test harness (rewrite plan P1.2, P1.3): several devices, each with
// its own engine, vault and Sync State DB, all signed in to one fake Drive whose
// change feed each engine reads from its own page token.
//
// Engines run without their background loops. The harness drives them one step
// at a time, so every test is deterministic: no timers, no sleeps. "Idle" means a
// full round over every online device changed nothing in Drive or in any vault.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

const (
	harnessVaultName = "MyVault"
	// maxSettleRounds bounds Settle: a sync that keeps changing things after this
	// many rounds is treated as not converging.
	maxSettleRounds = 12
	// harnessStartMs is the shared clock's starting time.
	harnessStartMs = 1_700_000_000_000
	// roundGap is how far the clock moves between Settle rounds, as time passes
	// between real sync passes. It exceeds echoTTL so stale echo records expire.
	roundGap = echoTTL + time.Second
)

// device is one simulated client: an engine with its own vault, store and sink,
// talking to the shared Drive through a deviceDrive.
type device struct {
	name    string
	eng     *Engine
	vault   *fakeVault
	drive   *deviceDrive
	sink    *fakeSink
	offline bool
}

// deviceDrive is one device's view of the shared fake Drive. It adds one-shot
// hooks that run just before this device's next upload, so a test can slip
// another device's write into the window between the engine's last check and
// its write (Drive has no conditional write to close that window).
//
// These are separate from fakeDrive's beforeCreateHook / beforeUpdateHook on
// purpose: those belong to the one shared Drive, fire for every device's writes
// and can't tell which device is writing. A race test needs a hook for one
// device's next write only, so it lives on that device's view.
type deviceDrive struct {
	*fakeDrive
	hookMu       sync.Mutex
	beforeUpdate func(fileID string)
	beforeCreate func(parentID, name string)
}

func (d *deviceDrive) UpdateFile(ctx context.Context, fileID, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	d.hookMu.Lock()
	hook := d.beforeUpdate
	d.beforeUpdate = nil
	d.hookMu.Unlock()
	if hook != nil {
		hook(fileID)
	}
	return d.fakeDrive.UpdateFile(ctx, fileID, mimeType, mtimeMs, data, stamp)
}

func (d *deviceDrive) CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	d.hookMu.Lock()
	hook := d.beforeCreate
	d.beforeCreate = nil
	d.hookMu.Unlock()
	if hook != nil {
		hook(parentID, name)
	}
	return d.fakeDrive.CreateFile(ctx, parentID, name, mimeType, mtimeMs, data, stamp)
}

// BeforeNextUpdate runs fn once, just before this device's next content update.
func (dev *device) BeforeNextUpdate(fn func(fileID string)) {
	dev.drive.hookMu.Lock()
	defer dev.drive.hookMu.Unlock()
	dev.drive.beforeUpdate = fn
}

// BeforeNextCreate runs fn once, just before this device's next file create.
func (dev *device) BeforeNextCreate(fn func(parentID, name string)) {
	dev.drive.hookMu.Lock()
	defer dev.drive.hookMu.Unlock()
	dev.drive.beforeCreate = fn
}

// harness runs several devices against one fake Drive.
type harness struct {
	t       *testing.T
	ctx     context.Context
	drive   *fakeDrive
	devices []*device
	// clockMs is the one clock every engine reads and every vault write stamps.
	// Atomic because engine timers may read it from their own goroutines.
	clockMs atomic.Int64
}

// newHarness starts one device per name against a fresh fake Drive with the
// automatic change feed turned on.
func newHarness(t *testing.T, names ...string) *harness {
	t.Helper()
	d := newFakeDrive()
	d.recordFeed = true
	h := &harness{t: t, ctx: context.Background(), drive: d}
	h.clockMs.Store(harnessStartMs)
	for _, name := range names {
		h.AddDevice(name)
	}
	return h
}

// AddDevice starts a new device. Like a fresh install it runs a Full Scan, so it
// picks up what is already in Drive before it follows the feed.
func (h *harness) AddDevice(name string) *device {
	h.t.Helper()
	dev := &device{
		name:  name,
		vault: newFakeVault(),
		drive: &deviceDrive{fakeDrive: h.drive},
		sink:  &fakeSink{},
	}
	dev.vault.clockMs = h.tick
	dev.eng = NewEngine(EngineDeps{
		Vault:       dev.vault,
		Drive:       dev.drive,
		Auth:        &fakeAuth{token: "refresh-tok"},
		Store:       syncstate.NewMemoryStore(),
		Sink:        dev.sink,
		Now:         func() time.Time { return time.UnixMilli(h.clockMs.Load()) },
		WorkerCount: 1,
	})
	// Exercise the drain gate as a real start does: nothing but an interactive
	// task on a known file runs until the first drain has been applied.
	dev.eng.drainGateInTests = true
	if err := dev.eng.Start(h.ctx, settings.DefaultSettings(), harnessVaultName, false); err != nil {
		h.t.Fatalf("%s: Start: %v", name, err)
	}
	dev.eng.SetVisible(true)
	h.t.Cleanup(dev.eng.Close)
	h.Step(dev) // the first drain opens the gate
	if dev.eng.gateClosedForTest() {
		h.t.Fatalf("%s: the first poll didn't open the drain gate", name)
	}
	if err := dev.eng.runFullScan(h.ctx); err != nil {
		h.t.Fatalf("%s: initial Full Scan: %v", name, err)
	}
	h.drain(dev)
	h.devices = append(h.devices, dev)
	return dev
}

// Device returns the device with the given name.
func (h *harness) Device(name string) *device {
	h.t.Helper()
	for _, dev := range h.devices {
		if dev.name == name {
			return dev
		}
	}
	h.t.Fatalf("no device %q", name)
	return nil
}

// tick moves the shared clock one second forward and returns the new time. Every
// user edit and every engine write to a vault takes a tick, so no two writes
// share an mtime.
func (h *harness) tick() int64 {
	return h.clockMs.Add(1000)
}

// Edit writes content to relPath in dev's vault, as the user would, and tells
// that device's engine. It doesn't sync; call Step or Settle.
func (h *harness) Edit(dev *device, relPath, content string) {
	h.t.Helper()
	_, existed, _ := dev.vault.Stat(h.ctx, relPath)
	mtime := h.tick()
	dev.vault.SetFile(relPath, content, mtime)
	kind := "modify"
	if !existed {
		kind = "create"
	}
	h.vaultEvent(dev, settings.VaultEventPayload{Kind: kind, Path: relPath, Size: int64(len(content)), MTimeMs: mtime})
}

// Delete moves relPath to dev's vault trash, as the user would.
func (h *harness) Delete(dev *device, relPath string) {
	h.t.Helper()
	if err := dev.vault.Trash(h.ctx, relPath); err != nil {
		h.t.Fatalf("%s: trash %s: %v", dev.name, relPath, err)
	}
	h.vaultEvent(dev, settings.VaultEventPayload{Kind: "delete", Path: relPath})
}

func (h *harness) vaultEvent(dev *device, ev settings.VaultEventPayload) {
	h.t.Helper()
	if err := dev.eng.OnVaultEvent(h.ctx, ev); err != nil {
		h.t.Fatalf("%s: vault event %+v: %v", dev.name, ev, err)
	}
}

// Rename renames oldPath to newPath in dev's vault, as the user would.
func (h *harness) Rename(dev *device, oldPath, newPath string) {
	h.t.Helper()
	if err := dev.vault.Rename(h.ctx, oldPath, newPath); err != nil {
		h.t.Fatalf("%s: rename %s: %v", dev.name, oldPath, err)
	}
	h.vaultEvent(dev, settings.VaultEventPayload{Kind: "rename", OldPath: oldPath, Path: newPath})
}

// assertAgree checks that every device holds the same files as Drive and that
// Drive holds no duplicate live items, without requiring the absence of
// conflicts (for cases that end in one).
func (h *harness) assertAgree() {
	h.t.Helper()
	h.Settle()
	driveFiles, dups := h.liveSyncedTree()
	if len(dups) > 0 {
		h.t.Errorf("Drive holds more than one live item at %v", dups)
	}
	for _, dev := range h.devices {
		if got := dev.contents(); !maps.Equal(got, driveFiles) {
			h.t.Errorf("%s vault differs from Drive:\n%s", dev.name, describeDiff(got, driveFiles))
		}
	}
}

// Offline stops dev from syncing; its local edits wait in its queue.
func (h *harness) Offline(dev *device) { dev.offline = true }

// Online lets dev sync again from the next Step or Settle.
func (h *harness) Online(dev *device) { dev.offline = false }

// Step runs one sync pass on dev: push what is queued locally, read the feed
// from dev's own token, then resolve what the feed brought in. An offline
// device does nothing.
func (h *harness) Step(dev *device) {
	h.t.Helper()
	if dev.offline {
		return
	}
	dev.eng.FlushLocalChanges()
	dev.eng.FlushPendingDeletes()
	h.drain(dev)
	if err := dev.eng.pollDriveChangesOnce(h.ctx); err != nil {
		h.t.Fatalf("%s: poll: %v", dev.name, err)
	}
	h.drain(dev)
}

func (h *harness) drain(dev *device) {
	h.t.Helper()
	drainQueueForTest(h.t, h.ctx, dev.eng)
}

// Settle steps every online device in turn until a full round changes nothing
// in Drive or in any vault, and fails the test if that takes more than
// maxSettleRounds rounds.
func (h *harness) Settle() {
	h.t.Helper()
	for range maxSettleRounds {
		h.clockMs.Add(roundGap.Milliseconds())
		before := h.fingerprint()
		for _, dev := range h.devices {
			h.Step(dev)
		}
		if h.fingerprint() == before {
			return
		}
	}
	h.t.Fatalf("devices did not settle within %d rounds", maxSettleRounds)
}

// fingerprint changes whenever Drive or any vault changes.
func (h *harness) fingerprint() string {
	var b strings.Builder
	fmt.Fprintf(&b, "drive=%d", h.drive.Mutations())
	for _, dev := range h.devices {
		dev.vault.mu.Lock()
		paths := slices.Sorted(maps.Keys(dev.vault.files))
		fmt.Fprintf(&b, "|%s", dev.name)
		for _, p := range paths {
			e := dev.vault.files[p]
			fmt.Fprintf(&b, ";%s@%d/%d", p, e.mtimeMs, len(e.data))
		}
		fmt.Fprintf(&b, ";trash=%d", len(dev.vault.trashed))
		dev.vault.mu.Unlock()
	}
	return b.String()
}

// contents returns path -> content for every file in dev's vault outside the
// config folder.
func (dev *device) contents() map[string]string {
	dev.vault.mu.Lock()
	defer dev.vault.mu.Unlock()
	out := make(map[string]string, len(dev.vault.files))
	for p, e := range dev.vault.files {
		if !isExcludedPath(p, dev.vault.cfgDir) {
			out[p] = string(e.data)
		}
	}
	return out
}

// AssertConverged is the one convergence check every multi-engine test uses
// (rewrite plan P1.3). After the devices settle, it requires that:
//   - every device is online and has no flagged conflict;
//   - Drive holds at most one live file or folder per path;
//   - every vault holds exactly the files Drive holds, with the same content;
//   - no content version was lost: each string in keep appears in some file;
//   - syncing is finished: a Full Scan and another round on every device make
//     no change in Drive.
func (h *harness) AssertConverged(keep ...string) {
	h.t.Helper()
	h.assertConverged(nil, keep)
}

// AssertConvergedWithConflicts is AssertConverged for a case that must end in
// manual conflicts: every device must flag exactly the conflicts in want
// (path -> ConflictState kind) and agree on everything else.
func (h *harness) AssertConvergedWithConflicts(want map[string]string, keep ...string) {
	h.t.Helper()
	h.assertConverged(want, keep)
}

func (h *harness) assertConverged(wantConflicts map[string]string, keep []string) {
	h.t.Helper()
	h.Settle()
	driveFiles, dups := h.liveSyncedTree()
	if len(dups) > 0 {
		h.t.Errorf("Drive holds more than one live item at %v", dups)
	}
	for _, dev := range h.devices {
		if dev.offline {
			h.t.Errorf("%s is offline; convergence needs every device online", dev.name)
			continue
		}
		if got := dev.contents(); !maps.Equal(got, driveFiles) {
			h.t.Errorf("%s vault differs from Drive:\n%s", dev.name, describeDiff(got, driveFiles))
		}
		got := make(map[string]string)
		for _, c := range dev.eng.ListConflicts() {
			got[c.Path] = c.Kind
		}
		if !maps.Equal(got, wantConflicts) && (len(got) > 0 || len(wantConflicts) > 0) {
			h.t.Errorf("%s flags conflicts %v, want %v", dev.name, got, wantConflicts)
		}
	}
	for _, want := range keep {
		found := false
		for _, c := range driveFiles {
			found = found || strings.Contains(c, want)
		}
		if !found {
			h.t.Errorf("content lost: no file contains %q", want)
		}
	}

	before := h.drive.Mutations()
	for _, dev := range h.devices {
		if dev.offline {
			continue
		}
		if err := dev.eng.runFullScan(h.ctx); err != nil {
			h.t.Errorf("%s: Full Scan: %v", dev.name, err)
		}
		h.drain(dev)
		h.Step(dev)
	}
	if after := h.drive.Mutations(); after != before {
		h.t.Errorf("not idle: a Full Scan and one more round made %d more Drive changes", after-before)
	}
}

// liveSyncedTree is Drive's live tree with the paths the engine never syncs (the
// vault config folder) left out, so it compares like for like with a vault.
func (h *harness) liveSyncedTree() (map[string]string, []string) {
	files, dups := h.drive.LiveTree()
	cfgDir := newFakeVault().cfgDir
	maps.DeleteFunc(files, func(p, _ string) bool { return isExcludedPath(p, cfgDir) })
	dups = slices.DeleteFunc(dups, func(p string) bool { return isExcludedPath(p, cfgDir) })
	return files, dups
}

// describeDiff lists the paths whose content differs between a vault and Drive.
func describeDiff(vault, drive map[string]string) string {
	paths := make(map[string]bool)
	for p := range vault {
		paths[p] = true
	}
	for p := range drive {
		paths[p] = true
	}
	sorted := slices.Sorted(maps.Keys(paths))
	var b strings.Builder
	for _, p := range sorted {
		v, inVault := vault[p]
		d, inDrive := drive[p]
		switch {
		case !inVault:
			fmt.Fprintf(&b, "  %s: only in Drive: %q\n", p, d)
		case !inDrive:
			fmt.Fprintf(&b, "  %s: only in vault: %q\n", p, v)
		case v != d:
			fmt.Fprintf(&b, "  %s: vault %q, Drive %q\n", p, v, d)
		}
	}
	return b.String()
}

// TestHarnessTwoDevicesEditAndPull is the Phase 1 exit case: an edit on either
// device reaches the other through Drive, and the devices converge.
func TestHarnessTwoDevicesEditAndPull(t *testing.T) {
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")

	h.Edit(a, "notes/hello.md", "hello from A\n")
	h.Settle()
	if got, ok := b.vault.GetText("notes/hello.md"); !ok || got != "hello from A\n" {
		t.Fatalf("B did not pull A's new file: ok=%v content=%q", ok, got)
	}

	h.Edit(b, "notes/hello.md", "hello from A\nand from B\n")
	h.Settle()
	if got, _ := a.vault.GetText("notes/hello.md"); got != "hello from A\nand from B\n" {
		t.Fatalf("A did not pull B's edit: %q", got)
	}

	h.AssertConverged("hello from A", "and from B")
}

// TestHarnessLateDeviceAndHeldFeed checks the harness itself: a device added
// later picks up existing files through its initial Full Scan, and a held feed
// keeps a change from other devices until it is released.
func TestHarnessLateDeviceAndHeldFeed(t *testing.T) {
	h := newHarness(t, "A")
	a := h.Device("A")
	h.Edit(a, "a.md", "one\n")
	h.Settle()

	b := h.AddDevice("B")
	if got, _ := b.vault.GetText("a.md"); got != "one\n" {
		t.Fatalf("late device B did not get a.md from its Full Scan: %q", got)
	}

	h.drive.HoldFeed()
	h.Edit(a, "a.md", "one\ntwo\n")
	h.Settle()
	if got, _ := b.vault.GetText("a.md"); got != "one\n" {
		t.Fatalf("B saw A's edit while the feed was held: %q", got)
	}
	h.drive.ReleaseFeed(-1)
	h.AssertConverged("two")
}

// TestHarnessEditAfterPullsIsUploaded guards the shared clock: a user edit made
// right after the engine pulled files must not share an mtime with one of the
// engine's own writes, or it would be swallowed as an echo.
func TestHarnessEditAfterPullsIsUploaded(t *testing.T) {
	h := newHarness(t)
	for i := range 10 {
		h.drive.SeedFile(h.drive.rootID, fmt.Sprintf("f%d.md", i), fmt.Sprintf("file %d\n", i), harnessStartMs, "")
	}
	b := h.AddDevice("B") // its Full Scan pulls all ten files
	// Edit the file the engine wrote last, before any time passes.
	var last LocalStat
	stats, _ := b.vault.ListAllStats(h.ctx)
	for _, st := range stats {
		if st.MTimeMs > last.MTimeMs {
			last = st
		}
	}
	h.Edit(b, last.Path, "edited on B\n")
	h.Step(b)
	files, _ := h.drive.LiveTree()
	if files[last.Path] != "edited on B\n" {
		t.Fatalf("B's edit to %s right after its pulls was not uploaded; Drive has %q", last.Path, files[last.Path])
	}
	h.AssertConverged("edited on B")
}

// TestHarnessTokenNeverMovesBackwards guards the held feed: a device that starts
// while entries are held gets a token at the visible end, and polling never
// hands it an earlier token.
func TestHarnessTokenNeverMovesBackwards(t *testing.T) {
	h := newHarness(t, "A")
	a := h.Device("A")
	h.Edit(a, "a.md", "one\n")
	h.Settle()
	h.drive.HoldFeed()
	h.Edit(a, "a.md", "one\ntwo\n")
	h.Settle()

	b := h.AddDevice("B")
	tokenAt := func() int {
		tok := b.eng.cache.ChangeToken().StartPageToken
		n, err := strconv.Atoi(strings.TrimPrefix(tok, feedTokenPrefix))
		if err != nil {
			t.Fatalf("B holds a token the feed didn't issue: %q", tok)
		}
		return n
	}
	start := tokenAt()
	h.Step(b)
	if after := tokenAt(); after < start {
		t.Fatalf("B's token moved backwards: %d -> %d", start, after)
	}
	h.drive.ReleaseFeed(-1)
	h.AssertConverged("two")
}
