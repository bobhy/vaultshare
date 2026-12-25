package syncstate

import "fmt"

// IndexedDB schema version and single-source-of-truth object store / index names.
const (
	IDBSchemaVersion uint = 2

	StoreFiles   = "files"
	StoreFolders = "folders"
	StoreMeta    = "meta"

	IndexDriveFileID = "byDriveFileId"
	IndexFolderPath  = "byPath"
)

// IndexSpec describes a secondary index created on an IndexedDB object store.
type IndexSpec struct {
	Name       string
	KeyPath    string
	Unique     bool
	MultiEntry bool
}

// SchemaTarget abstracts synchronous IndexedDB schema-upgrade operations
// permitted inside an onupgradeneeded callback.
type SchemaTarget interface {
	HasObjectStore(name string) (bool, error)
	CreateObjectStore(name, keyPath string, indexes ...IndexSpec) error
}

type schemaMigration struct {
	version uint
	apply   func(SchemaTarget) error
}

// ensureObjectStore creates name with keyPath and indexes only if it does not
// already exist, keeping upgrades non-destructive.
func ensureObjectStore(target SchemaTarget, name, keyPath string, indexes ...IndexSpec) error {
	exists, err := target.HasObjectStore(name)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return target.CreateObjectStore(name, keyPath, indexes...)
}

func ensureCoreStores(target SchemaTarget) error {
	if err := ensureObjectStore(
		target,
		StoreFiles,
		"path",
		IndexSpec{Name: IndexDriveFileID, KeyPath: "driveFileIds", Unique: false, MultiEntry: true},
	); err != nil {
		return err
	}
	if err := ensureObjectStore(
		target,
		StoreFolders,
		"driveFolderId",
		IndexSpec{Name: IndexFolderPath, KeyPath: "path", Unique: false, MultiEntry: false},
	); err != nil {
		return err
	}
	return ensureObjectStore(target, StoreMeta, "key")
}

// idbSchemaMigrations lists sequential, non-destructive IndexedDB schema steps.
//
// Append future v3+ migrations here. Note: github.com/bobhy/go-indexeddb's
// Upgrader does not currently expose the versionchange IDBTransaction
// (event.target.transaction); if a future migration must change an existing
// store's keyPath or copy rows atomically inside onupgradeneeded, extend
// bobhy/go-indexeddb to expose that transaction first.
var idbSchemaMigrations = []schemaMigration{
	{
		version: 1,
		apply:   ensureCoreStores,
	},
	{
		// v2 keeps all existing stores and rows intact. Cache.LoadAll already
		// defaults a missing meta["session"] row to SessionStatePending, so no
		// pre-release meta["fullScan"] translation shim is needed.
		version: 2,
		apply:   ensureCoreStores,
	},
}

// RunSchemaMigrations applies all registered IndexedDB schema migrations
// strictly greater than oldVersion and up to newVersion, inclusive, in
// ascending order without dropping existing object stores or rows.
func RunSchemaMigrations(target SchemaTarget, oldVersion, newVersion uint) error {
	return runSchemaMigrations(target, oldVersion, newVersion, idbSchemaMigrations)
}

func runSchemaMigrations(target SchemaTarget, oldVersion, newVersion uint, steps []schemaMigration) error {
	if target == nil {
		return fmt.Errorf("syncstate: nil SchemaTarget")
	}
	if newVersion < oldVersion {
		return fmt.Errorf("syncstate: cannot downgrade IndexedDB schema from v%d to v%d", oldVersion, newVersion)
	}
	if newVersion == oldVersion {
		return nil
	}

	byVersion := make(map[uint]schemaMigration, len(steps))
	var maxVersion uint
	for _, s := range steps {
		byVersion[s.version] = s
		if s.version > maxVersion {
			maxVersion = s.version
		}
	}
	if newVersion > maxVersion {
		return fmt.Errorf("syncstate: unsupported IndexedDB schema version %d (max %d)", newVersion, maxVersion)
	}

	for v := oldVersion + 1; v <= newVersion; v++ {
		step, ok := byVersion[v]
		if !ok {
			return fmt.Errorf("syncstate: missing IndexedDB schema migration for v%d", v)
		}
		if err := step.apply(target); err != nil {
			return fmt.Errorf("syncstate: IndexedDB schema migration v%d: %w", v, err)
		}
	}
	return nil
}
