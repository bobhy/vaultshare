// Package syncengine implements VaultShare V2's pure-Go synchronization engine:
// two-lane priority scheduling, per-path leases, symmetric rename correlation,
// N-version conflict resolution, changes.list delta polling, and randomized
// pause-aware Full Scan auditing.
//
// One coordinator goroutine owns all scheduling state (coordinator.go) and talks
// to everything else by typed messages; file workers and a system worker (polls,
// Full Scan) do the I/O, and a vault-event goroutine handles local events in
// order. Only syncstate.Cache is shared between goroutines.
//
// All host I/O (Obsidian Vault, Google Drive API, Auth secrets, and UI event
// delivery) is abstracted behind VaultPort, DrivePort, AuthPort, and EventSink
// so the entire engine runs natively under go test ./go/syncengine/...
package syncengine
