package syncengine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestInitialSyncStartupDetection(t *testing.T) {
	t.Run("consistent SessionStateDone resumes without prompt or startup Full Scan", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			store := syncstate.NewMemoryStore()
			now := time.Now()
			if err := store.PutMeta(ctx, syncstate.MetaKeySession, syncstate.SessionMeta{
				State:             syncstate.SessionStateDone,
				Policy:            syncstate.InitialPolicyMerge,
				LastCompletedAtMs: now.Add(-time.Minute).UnixMilli(),
			}); err != nil {
				t.Fatal(err)
			}
			d := newFakeDrive()
			d.recordFeed = true
			scans := 0
			d.onListChildren = func(string) { scans++ }
			v := newFakeVault()
			baseMs := now.UnixMilli() - 60_000
			v.SetFile("both.md", "same", baseMs)
			d.SeedFile(d.rootID, "both.md", "diff", baseMs+100, "rev-1")

			eng := NewEngine(EngineDeps{
				Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
				Store: store, Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
			})
			t.Cleanup(eng.Close)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()

			if st := eng.GlobalStatus(); st.AwaitingInitialSync {
				t.Fatalf("unexpected AwaitingInitialSync on consistent DB: %+v", st)
			}
			if scans != 0 {
				t.Fatalf("expected 0 Full Scans on recent done session, got %d", scans)
			}
		})
	})

	t.Run("both empty and absent Drive root auto-merges cleanly and skips Full Scan", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			d := newFakeDrive()
			d.syncRootAbsent = true
			d.recordFeed = true
			scans := 0
			d.onListChildren = func(string) { scans++ }
			v := newFakeVault()

			eng := NewEngine(EngineDeps{
				Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
				Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
			})
			t.Cleanup(eng.Close)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()

			if st := eng.GlobalStatus(); st.AwaitingInitialSync {
				t.Fatalf("empty session should auto-merge without prompt: %+v", st)
			}
			if eng.cache.Session().State != syncstate.SessionStateDone {
				t.Fatalf("Session.State = %q, want %q", eng.cache.Session().State, syncstate.SessionStateDone)
			}
			if eng.cache.SyncRoot().RootFolderID == "" {
				t.Fatal("expected sync root ensured after empty auto-merge")
			}
			// Only the startup probe ListChildren is not needed when FindSyncRoot returns notCreated.
			if scans != 0 {
				t.Fatalf("expected 0 scans when absent Drive root + empty local, got %d", scans)
			}
		})
	})

	t.Run("both populated holds sync and sets AwaitingInitialSync until confirmed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			d := newFakeDrive()
			d.recordFeed = true
			baseMs := time.Now().UnixMilli() - 60_000
			d.SeedFile(d.rootID, "remote.md", "remote only", baseMs+200, "r1")
			v := newFakeVault()
			v.SetFile("local.md", "local only", baseMs+100)

			eng := NewEngine(EngineDeps{
				Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
				Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
			})
			t.Cleanup(eng.Close)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()

			st := eng.GlobalStatus()
			if !st.AwaitingInitialSync || !eng.syncBlocked() {
				t.Fatalf("expected AwaitingInitialSync hold when both populated: %+v blocked=%v", st, eng.syncBlocked())
			}
			if driveHasFile(d, "local.md", "local only") {
				t.Fatal("local file synced before user chose initial sync policy")
			}
			if _, ok := v.GetText("remote.md"); ok {
				t.Fatal("Drive file pulled before user chose initial sync policy")
			}
		})
	})

	t.Run("ClearAllState sets ForcePrompt and prompts even when both empty", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, _, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			if err := eng.ClearAllState(ctx); err != nil {
				t.Fatalf("ClearAllState: %v", err)
			}
			synctest.Wait()

			sess := eng.cache.Session()
			if sess.State != syncstate.SessionStatePending || !sess.ForcePrompt {
				t.Fatalf("Session after ClearAllState = %+v, want pending+ForcePrompt", sess)
			}
			if !eng.GlobalStatus().AwaitingInitialSync {
				t.Fatal("expected AwaitingInitialSync=true after ClearAllState even when empty")
			}
		})
	})
}

func TestInitialSyncSummaryAndConfirmCancellation(t *testing.T) {
	ctx := context.Background()
	d := newFakeDrive()
	d.syncRootAbsent = true
	v := newFakeVault()
	// Config/trash files count as empty.
	v.SetFile(v.ConfigDir()+"/app.json", "{}", 1_700_000_000_100)

	eng, _, _, _, _ := newTestEngineWithDeps(t, v, d)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatal(err)
	}
	// Trigger ForcePrompt so pending stays open for summary test.
	if err := eng.ClearAllState(ctx); err != nil {
		t.Fatal(err)
	}

	sum, err := eng.GetInitialSyncSummary(ctx)
	if err != nil {
		t.Fatalf("GetInitialSyncSummary: %v", err)
	}
	if sum.LocalStatus != "empty" {
		t.Fatalf("LocalStatus = %q, want empty", sum.LocalStatus)
	}

	// ConfirmInitialSync works immediately and clears probe.
	if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{Policy: syncstate.InitialPolicyMerge}); err != nil {
		t.Fatalf("ConfirmInitialSync: %v", err)
	}
	if eng.GlobalStatus().AwaitingInitialSync {
		t.Fatal("expected AwaitingInitialSync cleared after ConfirmInitialSync")
	}
	if eng.cache.Session().State != syncstate.SessionStateDone {
		t.Fatalf("empty both sides under merge should transition to done, got %+v", eng.cache.Session())
	}
}

func TestInitialSyncPoliciesAndProtections(t *testing.T) {
	t.Run("preferDrive overwrites differing files, re-baselines identical, and keeps or deletes local-only", func(t *testing.T) {
		cases := []struct {
			name            string
			deleteUnmatched bool
			wantLocalOnly   bool
			wantInTrash     bool
		}{
			{name: "keep local-only uploads it", deleteUnmatched: false, wantLocalOnly: true, wantInTrash: false},
			{name: "delete local-only moves it to trash", deleteUnmatched: true, wantLocalOnly: false, wantInTrash: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := context.Background()
					d := newFakeDrive()
					d.recordFeed = true
					baseMs := time.Now().UnixMilli() - 60_000
					d.SeedFile(d.rootID, "same.md", "identical", baseMs+100, "rev-same")
					dfDiff := d.SeedFile(d.rootID, "diff.md", "drive wins", baseMs+200, "rev-diff")
					d.SeedFile(d.rootID, "remote-only.md", "from drive", baseMs+300, "rev-rem")

					v := newFakeVault()
					v.SetFile("same.md", "identical", baseMs+100)
					v.SetFile("diff.md", "local loses", baseMs+150)
					v.SetFile("local-only.md", "orphan local", baseMs+120)

					var downloads []string
					d.onDownloadFile = func(id string) { downloads = append(downloads, id) }

					eng := NewEngine(EngineDeps{
						Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
						Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
					})
					t.Cleanup(eng.Close)
					if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()

					if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
						Policy:          syncstate.InitialPolicyPreferDrive,
						DeleteUnmatched: tc.deleteUnmatched,
					}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()

					if got, _ := v.GetText("diff.md"); got != "drive wins" {
						t.Fatalf("diff.md = %q, want %q", got, "drive wins")
					}
					if got, _ := v.GetText("remote-only.md"); got != "from drive" {
						t.Fatalf("remote-only.md = %q, want %q", got, "from drive")
					}
					// Identical checksums re-baseline with zero download transfer.
					for _, dl := range downloads {
						if dl == dfDiff.ID {
							continue
						}
					}
					if rec, ok := eng.cache.GetFile("same.md"); !ok || rec.LastSynced == nil {
						t.Fatalf("same.md should be re-baselined, got %+v", rec)
					}
					for _, id := range downloads {
						if id != dfDiff.ID && !strings.Contains(driveFileName(d, id), "remote-only") {
							t.Fatalf("unexpected download for identical file %s (%s)", id, driveFileName(d, id))
						}
					}

					if gotLocal := driveHasFile(d, "local-only.md", "orphan local"); gotLocal != tc.wantLocalOnly {
						t.Fatalf("local-only.md uploaded = %v, want %v", gotLocal, tc.wantLocalOnly)
					}
					inTrash, _ := v.ExistsInTrash(ctx, "local-only.md", int64(len("orphan local")))
					if inTrash != tc.wantInTrash {
						t.Fatalf("local-only.md in trash = %v, want %v", inTrash, tc.wantInTrash)
					}
					if eng.cache.Session().State != syncstate.SessionStateDone {
						t.Fatalf("session State = %q, want done", eng.cache.Session().State)
					}
				})
			})
		}
	})

	t.Run("preferDrive falls back to SyncResolution/Manual when Drive has duplicates at a path", func(t *testing.T) {
		ctx := context.Background()
		d := newFakeDrive()
		v := newFakeVault()
		v.SetFile("dup.md", "local\n", 1_700_000_000_100)
		d.SeedFile(d.rootID, "dup.md", "drive A\n", 1_700_000_000_200, "r1")
		d.SeedFile(d.rootID, "dup.md", "drive B\n", 1_700_000_000_300, "r2")

		eng := NewEngine(EngineDeps{
			Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		cfg := settings.DefaultSettings()
		cfg.SyncResolution = []string{settings.ResolutionManual}
		if err := eng.Start(ctx, cfg, "MyVault", false); err != nil {
			t.Fatal(err)
		}
		if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{Policy: syncstate.InitialPolicyPreferDrive}); err != nil {
			t.Fatal(err)
		}
		if err := eng.resolvePath(ctx, "dup.md"); err != nil {
			t.Fatal(err)
		}
		rec, _ := eng.cache.GetFile("dup.md")
		if rec.Conflict == nil || rec.Conflict.Kind != syncstate.ConflictVersions {
			t.Fatalf("expected Drive duplicates under preferDrive to fall back to manual ConflictVersions, got %+v", rec)
		}
	})

	t.Run("preferDrive protects postStartLocal edits made after policy confirmation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			d := newFakeDrive()
			d.recordFeed = true
			baseMs := time.Now().UnixMilli() - 60_000
			d.SeedFile(d.rootID, "edited.md", "drive version\n", baseMs+200, "r1")
			v := newFakeVault()
			v.SetFile("edited.md", "initial local\n", baseMs+100)

			eng := NewEngine(EngineDeps{
				Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
				Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
			})
			t.Cleanup(eng.Close)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()

			if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
				Policy:          syncstate.InitialPolicyPreferDrive,
				DeleteUnmatched: true,
			}); err != nil {
				t.Fatal(err)
			}

			// Immediately edit and create locally while initial sync is running.
			localEdit(t, eng, v, "post-create.md", "user new note", "create")
			localEdit(t, eng, v, "edited.md", "user fresh edit\n", "modify")
			eng.FlushLocalChanges()
			synctest.Wait()

			if !driveHasFile(d, "post-create.md", "user new note") {
				t.Fatal("post-start local create was not protected/uploaded under preferDrive")
			}
			got, _ := v.GetText("edited.md")
			if !strings.Contains(got, "user fresh edit") {
				t.Fatalf("post-start local edit was overwritten by preferDrive: %q", got)
			}
		})
	})

	t.Run("preferLocal pushes local copies, trashes Drive duplicates, and keeps or trashes Drive-only", func(t *testing.T) {
		for _, delUnmatched := range []bool{false, true} {
			t.Run(fmt.Sprintf("deleteUnmatched=%v", delUnmatched), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := context.Background()
					d := newFakeDrive()
					d.recordFeed = true
					baseMs := time.Now().UnixMilli() - 60_000
					dfConflict := d.SeedFile(d.rootID, "conflict.md", "drive version", baseMs+900, "r1")
					dfDup := d.SeedFile(d.rootID, "conflict.md", "drive dup", baseMs+950, "r2")
					dfRemoteOnly := d.SeedFile(d.rootID, "remote-only.md", "drive only", baseMs+300, "r3")

					v := newFakeVault()
					v.SetFile("conflict.md", "local wins", baseMs+100)
					v.SetFile("local-only.md", "local only", baseMs+100)

					eng := NewEngine(EngineDeps{
						Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
						Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
					})
					t.Cleanup(eng.Close)
					if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()

					if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
						Policy:          syncstate.InitialPolicyPreferLocal,
						DeleteUnmatched: delUnmatched,
					}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()

					if !driveHasFile(d, "conflict.md", "local wins") {
						t.Fatal("preferLocal did not upload local conflict.md to Drive")
					}
					if !driveIsTrashed(d, dfDup.ID) && !driveIsTrashed(d, dfConflict.ID) {
						t.Fatal("expected extra Drive duplicate trashed")
					}
					if !driveHasFile(d, "local-only.md", "local only") {
						t.Fatal("preferLocal did not upload local-only.md")
					}
					if delUnmatched {
						if !driveIsTrashed(d, dfRemoteOnly.ID) {
							t.Fatal("expected Drive-only file trashed when deleteUnmatched=true")
						}
						if _, ok := v.GetText("remote-only.md"); ok {
							t.Fatal("remote-only.md should not be downloaded when deleteUnmatched=true")
						}
					} else {
						if txt, ok := v.GetText("remote-only.md"); !ok || txt != "drive only" {
							t.Fatalf("expected Drive-only file downloaded when deleteUnmatched=false, got (%q, %v)", txt, ok)
						}
					}
				})
			})
		}
	})
}

func TestInitialSyncOpenFilePriorityAndEarlyLock(t *testing.T) {
	cases := []struct {
		name          string
		policy        string
		wantEarlyLock bool
	}{
		{name: "merge uses EarlyLock", policy: syncstate.InitialPolicyMerge, wantEarlyLock: true},
		{name: "preferDrive uses EarlyLock", policy: syncstate.InitialPolicyPreferDrive, wantEarlyLock: true},
		{name: "preferLocal never uses EarlyLock", policy: syncstate.InitialPolicyPreferLocal, wantEarlyLock: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := newFakeDrive()
			v := newFakeVault()
			eng, _, _, _, _ := newTestEngineWithDeps(t, v, d)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
				t.Fatal(err)
			}
			if err := eng.cache.PutSession(ctx, syncstate.SessionMeta{
				State:       syncstate.SessionStateRunning,
				Policy:      tc.policy,
				StartedAtMs: eng.now().UnixMilli() - 1000,
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"open.md"}, "open.md")
			eng.TriggerEventSync(ctx, "open", "open.md")

			task := eng.tryTakeJob()
			if task == nil || task.Path != "open.md" || task.Priority != PriorityInteractive {
				t.Fatalf("popped task = %+v, want open.md at PriorityInteractive", task)
			}
			if task.EarlyLock != tc.wantEarlyLock {
				t.Fatalf("task.EarlyLock = %v, want %v for policy %q", task.EarlyLock, tc.wantEarlyLock, tc.policy)
			}
		})
	}
}

func TestInitialSyncDeleteUnmatchedMassGuard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy string
		side   string
	}{
		{name: "preferDrive local-only guard", policy: syncstate.InitialPolicyPreferDrive, side: "local"},
		{name: "preferLocal drive-only guard", policy: syncstate.InitialPolicyPreferLocal, side: "drive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("20 unmatched files auto-trash without guard", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := context.Background()
					d := newFakeDrive()
					d.recordFeed = true
					v := newFakeVault()
					baseMs := time.Now().UnixMilli() - 60_000
					d.SeedFile(d.rootID, "shared.md", "same", baseMs, "r0")
					v.SetFile("shared.md", "same", baseMs)
					for i := range 20 {
						name := fmt.Sprintf("u%02d.md", i)
						if tc.side == "local" {
							v.SetFile(name, "local", baseMs)
						} else {
							d.SeedFile(d.rootID, name, "drive", baseMs, "")
						}
					}

					eng := NewEngine(EngineDeps{
						Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
						Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
					})
					t.Cleanup(eng.Close)
					if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
						Policy:          tc.policy,
						DeleteUnmatched: true,
					}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()

					if st := eng.GlobalStatus(); st.PendingInitialDeletes != nil {
						t.Fatalf("unexpected PendingInitialDeletes guard at 20 files: %+v", st.PendingInitialDeletes)
					}
					if eng.cache.Session().State != syncstate.SessionStateDone {
						t.Fatalf("session State = %q, want done", eng.cache.Session().State)
					}
				})
			})

			t.Run("21 unmatched files pause and resolve confirm or keep", func(t *testing.T) {
				for _, confirmDelete := range []bool{true, false} {
					t.Run(fmt.Sprintf("confirm=%v", confirmDelete), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							ctx := context.Background()
							d := newFakeDrive()
							d.recordFeed = true
							v := newFakeVault()
							sink := &fakeSink{}
							baseMs := time.Now().UnixMilli() - 60_000
							d.SeedFile(d.rootID, "shared.md", "same", baseMs, "r0")
							v.SetFile("shared.md", "same", baseMs)
							for i := range 21 {
								name := fmt.Sprintf("u%02d.md", i)
								if tc.side == "local" {
									v.SetFile(name, "local", baseMs)
								} else {
									d.SeedFile(d.rootID, name, "drive", baseMs, "")
								}
							}

							eng := NewEngine(EngineDeps{
								Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
								Store: syncstate.NewMemoryStore(), Sink: sink, Now: time.Now, WorkerCount: 1,
							})
							t.Cleanup(eng.Close)
							if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
								t.Fatal(err)
							}
							synctest.Wait()
							if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
								Policy:          tc.policy,
								DeleteUnmatched: true,
							}); err != nil {
								t.Fatal(err)
							}
							synctest.Wait()

							st := eng.GlobalStatus()
							if st.PendingInitialDeletes == nil || st.PendingInitialDeletes.Count != 21 || st.PendingInitialDeletes.Side != tc.side {
								t.Fatalf("PendingInitialDeletes = %+v, want Count=21 Side=%s", st.PendingInitialDeletes, tc.side)
							}
							if !strings.Contains(noticesOf(sink), "21 ") {
								t.Fatalf("expected persistent notice naming 21 files, got %q", noticesOf(sink))
							}
							if eng.cache.Session().State != syncstate.SessionStateRunning {
								t.Fatalf("session State = %q while waiting for guard", eng.cache.Session().State)
							}

							if err := eng.ResolveInitialDeleteGuard(ctx, confirmDelete); err != nil {
								t.Fatalf("ResolveInitialDeleteGuard: %v", err)
							}
							synctest.Wait()

							if eng.GlobalStatus().PendingInitialDeletes != nil {
								t.Fatal("PendingInitialDeletes still set after ResolveInitialDeleteGuard")
							}
							if eng.cache.Session().State != syncstate.SessionStateDone {
								t.Fatalf("session State = %q, want done after resolving guard", eng.cache.Session().State)
							}
							if tc.side == "local" {
								_, localPresent, _ := v.Stat(ctx, "u00.md")
								if confirmDelete && localPresent {
									t.Fatal("u00.md not trashed locally after confirmDelete=true")
								}
								if !confirmDelete && !driveHasFile(d, "u00.md", "local") {
									t.Fatal("u00.md not synced to Drive after confirmDelete=false")
								}
							} else {
								_, localPresent, _ := v.Stat(ctx, "u00.md")
								if !confirmDelete && !localPresent {
									t.Fatal("u00.md not pulled locally after confirmDelete=false")
								}
								if confirmDelete && driveHasFile(d, "u00.md", "drive") {
									t.Fatal("u00.md not trashed on Drive after confirmDelete=true")
								}
							}
						})
					})
				}
			})
		})
	}
}

func TestInitialSyncCleanCompletionInvariantAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store := syncstate.NewMemoryStore()
		d := newFakeDrive()
		d.recordFeed = true
		baseMs := time.Now().UnixMilli() - 60_000
		d.SeedFile(d.rootID, "a.md", "from drive", baseMs+200, "r1")
		v := newFakeVault()

		// Persist interrupted initial sync state directly in Store.
		if err := store.PutMeta(ctx, syncstate.MetaKeySession, syncstate.SessionMeta{
			State:       syncstate.SessionStateRunning,
			Policy:      syncstate.InitialPolicyPreferDrive,
			StartedAtMs: baseMs,
		}); err != nil {
			t.Fatal(err)
		}

		// Block DownloadFile briefly so we observe State=="running" after scan completes
		// until queued initial task drains!
		dlStarted := make(chan struct{})
		dlRelease := make(chan struct{})
		d.onDownloadFile = func(string) {
			close(dlStarted)
			<-dlRelease
		}

		eng := NewEngine(EngineDeps{
			Vault: v, Drive: d, Auth: &fakeAuth{token: "refresh-tok"},
			Store: store, Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatal(err)
		}

		<-dlStarted
		if eng.GlobalStatus().AwaitingInitialSync {
			t.Fatal("interrupted running session must resume without prompting")
		}
		if eng.cache.Session().State != syncstate.SessionStateRunning {
			t.Fatalf("State flipped to %q before queued initial task drained", eng.cache.Session().State)
		}

		close(dlRelease)
		synctest.Wait()
		if eng.cache.Session().State != syncstate.SessionStateDone || eng.cache.Session().LastCompletedAtMs == 0 {
			t.Fatalf("expected State=done after initial tasks drained, got %+v", eng.cache.Session())
		}
	})
}

func TestInitialSyncCatchUpExcludesDialogWaitTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		v := newFakeVault()
		d := newFakeDrive()
		v.SetFile("local.md", "local", 1_700_000_000_100)
		d.SeedFile(d.rootID, "remote.md", "remote", 1_700_000_000_100, "")

		eng := NewEngine(EngineDeps{
			Vault:       v,
			Drive:       d,
			Auth:        &fakeAuth{token: "refresh-tok"},
			Store:       syncstate.NewMemoryStore(),
			Sink:        &fakeSink{},
			Now:         time.Now,
			WorkerCount: 1,
		})
		t.Cleanup(eng.Close)

		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		if !eng.GlobalStatus().AwaitingInitialSync {
			t.Fatal("expected awaitingInitialSync=true")
		}
		if cu := eng.metrics.CatchUp(); cu.Running {
			t.Fatalf("expected CatchUp().Running=false while awaiting Initial Sync dialog, got %+v", cu)
		}

		// User leaves the dialog open for 2 minutes before deciding.
		time.Sleep(2 * time.Minute)
		synctest.Wait()

		if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{
			Policy:          syncstate.InitialPolicyPreferDrive,
			DeleteUnmatched: true,
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		cu := eng.metrics.CatchUp()
		if cu.Running {
			t.Fatalf("expected CatchUp to finish after drain, got %+v", cu)
		}
		if cu.LastMs >= 10_000 {
			t.Fatalf("CatchUp.LastMs = %d ms, dialog wait time leaked into catch-up metric", cu.LastMs)
		}
	})
}

func newTestEngineWithDeps(t *testing.T, v VaultPort, d DrivePort) (*Engine, VaultPort, DrivePort, *fakeAuth, *fakeSink) {
	t.Helper()
	a := &fakeAuth{token: "refresh-tok"}
	s := &fakeSink{}
	eng := NewEngine(EngineDeps{
		Vault: v, Drive: d, Auth: a,
		Store: syncstate.NewMemoryStore(), Sink: s,
		Now: func() time.Time { return time.UnixMilli(1_700_000_010_000) },
	})
	t.Cleanup(eng.Close)
	return eng, v, d, a, s
}

func driveFileName(d *fakeDrive, id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.nodes[id]; ok {
		return n.file.Name
	}
	return ""
}

func driveIsTrashed(d *fakeDrive, id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[id]
	return !ok || n.file.Trashed
}
