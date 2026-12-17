# Initial Sync, Continuous Sync Modes, and Indicator Implementation Plan

Tracking checklist for implementing the finalized `dev-docs/*.md` specifications and single-instance view focusing. Retire to `archived/initial-sync-plan.md` once all phases are verified.

## Phase 1 — Shared Types, Codegen & Sync State DB v2
- [x] Update `go/settings/settings.go` & `go/settings/settings_test.go` (`ContinuousSyncMode`, `DrivePollIntervalMs`, `InitialDeleteGuard`, `AwaitingInitialSync`, `PendingInitialDeletes`, consolidated RPC payloads; drop `DisableTextMerge`, `DrivePollActiveMs`, `DrivePollIdleMs`, `RequestPollRequest`, `SyncStatusSnapshot.PollIntervalMs`).
- [x] Update `go/cmd/gents/main.go` & `go/cmd/gents/main_test.go`; regenerate `src/settings.generated.ts`.
- [x] Update `go/syncstate/{types.go,cache.go,memory.go,store_test.go}` & `go/cmd/plugin/idb_store.go` (`idbSchemaVersion = 2`, `MetaKeySession`, `SessionMeta`, `ResetSyncScope` with `ForcePrompt: false`, `ClearAll` with `ForcePrompt: true` retaining `driveAccount`).

## Phase 2 — Drive API
- [x] Add read-only `FindSyncRoot(ctx, syncRootFolder)` to `go/gdrive/client.go`, `DrivePort` (`go/syncengine/ports.go`), and `fakeDrive` (`go/syncengine/fakes_test.go`).
- [x] Add unit tests in `go/gdrive/client_test.go`.

## Phase 3 — Go Sync Engine
- [x] Implement Single (`dirtyLocal` + trailing `localMaxWaitMs` idle flush timer, disabled periodic poll timer, mobile wake check + retry wake) and Multi (per-path debounce + fixed `DrivePollIntervalMs` timer) continuous sync modes; remove adaptive cadence and `autoScanRetrySpacing`; add dedicated `scanTimer`.
- [x] Implement `TriggerEventSync(ctx, reason, path)` and `FlushPending(ctx, poll)` (removing `RequestPoll`, `FlushPath`, `FlushHighPriority`, `FlushAndPoll`, and `"open"` from `OnVaultEvent`).
- [x] Implement initial sync session detection, `initialSyncChecking`/`awaitingInitialSync`/`pendingInitialDeletes` holds, bounded progressive BFS Drive inventory (`GetInitialSyncSummary`), `ConfirmInitialSync`, `preferDrive`/`preferLocal` with `postStartLocal`/`StartedAtMs` protection, untouched open-file `PriorityInteractive`/`EarlyLock`, >20-file `DeleteUnmatched` guard (`ResolveInitialDeleteGuard`), and clean completion invariant (`State = "done"` only after initial tasks drain).
- [x] Add `go/syncengine/initialsync_test.go` and update affected `go/syncengine/*_test.go` suites (`go test -race -count=1 ./go/...`).

## Phase 4 — Wasm Bridge, TypeScript Shell, UI & Single-Instance Views
- [x] Update `go/cmd/plugin/service.go` RPC handlers and rebuild `plugin.wasm`.
- [x] Update `src/wasm/validators.ts`, `src/wasm/bridge.ts`, `src/sync-triggers.ts`, `src/ui/flush-pending.ts`, and `src/main.ts` (`file-open` -> `triggerEventSync`, `reset-sync-history` command, auto-open `InitialSyncModal`, single-instance `activateView` focus).
- [x] Update `dev-docs/bridge-ui-design.md` §5 for single-instance view focusing.
- [x] Create `src/ui/initial-sync-modal.ts`; update `src/ui/global-status-bar.ts`, `src/ui/sync-status-view.ts`, `src/settings.ts`, and `styles.css`.
- [x] Add `Modal` mock to `src/__mocks__/obsidian.ts`; create `src/ui/initial-sync-modal.test.ts`; update affected Vitest suites (`src/main.test.ts`, `src/settings.test.ts`, `src/sync-triggers.test.ts`, `src/wasm/*.test.ts`, `src/ui/*.test.ts`).

## Phase 5 — Verification & Cleanup
- [x] Run `npm run build:wasm && go test -race -count=1 ./go/... && npm test && npm run build && npm run lint`.
- [x] Verify zero stale references to removed symbols across `go/`, `src/`, `styles.css`.
- [x] Update `dev-docs/backlog.md` if needed and move this plan file to `archived/initial-sync-plan.md`.
