package syncstate

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

type fakeStoreDef struct {
	keyPath string
	indexes []IndexSpec
}

type fakeSchemaTarget struct {
	stores  map[string]fakeStoreDef
	rows    map[string][]string
	created []string
	mutated bool
}

func newFakeSchemaTarget() *fakeSchemaTarget {
	return &fakeSchemaTarget{
		stores: make(map[string]fakeStoreDef),
		rows:   make(map[string][]string),
	}
}

func (f *fakeSchemaTarget) HasObjectStore(name string) (bool, error) {
	_, ok := f.stores[name]
	return ok, nil
}

func (f *fakeSchemaTarget) CreateObjectStore(name, keyPath string, indexes ...IndexSpec) error {
	if _, exists := f.stores[name]; exists {
		return fmt.Errorf("object store %q already exists", name)
	}
	f.stores[name] = fakeStoreDef{
		keyPath: keyPath,
		indexes: slices.Clone(indexes),
	}
	f.created = append(f.created, name)
	f.mutated = true
	return nil
}

func TestRunSchemaMigrationsFreshInstall(t *testing.T) {
	target := newFakeSchemaTarget()
	if err := RunSchemaMigrations(target, 0, IDBSchemaVersion); err != nil {
		t.Fatalf("RunSchemaMigrations(0, %d): %v", IDBSchemaVersion, err)
	}

	wantStores := map[string]fakeStoreDef{
		StoreFiles: {
			keyPath: "path",
			indexes: []IndexSpec{{Name: IndexDriveFileID, KeyPath: "driveFileIds", Unique: false, MultiEntry: true}},
		},
		StoreFolders: {
			keyPath: "driveFolderId",
			indexes: []IndexSpec{{Name: IndexFolderPath, KeyPath: "path", Unique: false, MultiEntry: false}},
		},
		StoreMeta: {
			keyPath: "key",
		},
	}
	if !reflect.DeepEqual(target.stores, wantStores) {
		t.Fatalf("stores = %+v, want %+v", target.stores, wantStores)
	}
}

func TestRunSchemaMigrationsUpgradePreservesExistingStoresAndRows(t *testing.T) {
	target := newFakeSchemaTarget()
	target.stores[StoreFiles] = fakeStoreDef{
		keyPath: "path",
		indexes: []IndexSpec{{Name: IndexDriveFileID, KeyPath: "driveFileIds", Unique: false, MultiEntry: true}},
	}
	target.stores[StoreFolders] = fakeStoreDef{
		keyPath: "driveFolderId",
		indexes: []IndexSpec{{Name: IndexFolderPath, KeyPath: "path", Unique: false, MultiEntry: false}},
	}
	target.stores[StoreMeta] = fakeStoreDef{keyPath: "key"}
	target.rows[StoreFiles] = []string{"a.md", "b.md"}
	target.rows[StoreFolders] = []string{"fld-1"}
	target.rows[StoreMeta] = []string{"clientId", "driveAccount"}

	if err := RunSchemaMigrations(target, 1, IDBSchemaVersion); err != nil {
		t.Fatalf("RunSchemaMigrations(1, %d): %v", IDBSchemaVersion, err)
	}
	if len(target.created) != 0 {
		t.Fatalf("expected no CreateObjectStore calls on complete v1 DB, got %v", target.created)
	}
	if !slices.Equal(target.rows[StoreFiles], []string{"a.md", "b.md"}) ||
		!slices.Equal(target.rows[StoreFolders], []string{"fld-1"}) ||
		!slices.Equal(target.rows[StoreMeta], []string{"clientId", "driveAccount"}) {
		t.Fatalf("existing rows were not preserved: %+v", target.rows)
	}
}

func TestRunSchemaMigrationsPartialV1CreatesOnlyMissingStore(t *testing.T) {
	target := newFakeSchemaTarget()
	target.stores[StoreFiles] = fakeStoreDef{keyPath: "path"}
	target.stores[StoreFolders] = fakeStoreDef{keyPath: "driveFolderId"}
	target.rows[StoreFiles] = []string{"keep.md"}
	target.rows[StoreFolders] = []string{"fld-keep"}

	if err := RunSchemaMigrations(target, 1, IDBSchemaVersion); err != nil {
		t.Fatalf("RunSchemaMigrations(1, %d): %v", IDBSchemaVersion, err)
	}
	if !slices.Equal(target.created, []string{StoreMeta}) {
		t.Fatalf("created = %v, want [%s]", target.created, StoreMeta)
	}
	if !slices.Equal(target.rows[StoreFiles], []string{"keep.md"}) ||
		!slices.Equal(target.rows[StoreFolders], []string{"fld-keep"}) {
		t.Fatalf("existing rows lost during partial upgrade: %+v", target.rows)
	}
}

func TestRunSchemaMigrationsNoOpAndInvalidVersions(t *testing.T) {
	tests := []struct {
		name       string
		oldVersion uint
		newVersion uint
		wantErr    bool
	}{
		{name: "noop same version", oldVersion: 2, newVersion: 2, wantErr: false},
		{name: "rejects downgrade", oldVersion: 3, newVersion: 2, wantErr: true},
		{name: "rejects unsupported target", oldVersion: 2, newVersion: 99, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := newFakeSchemaTarget()
			err := RunSchemaMigrations(target, tc.oldVersion, tc.newVersion)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %d -> %d, got nil", tc.oldVersion, tc.newVersion)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %d -> %d: %v", tc.oldVersion, tc.newVersion, err)
			}
			if target.mutated {
				t.Fatalf("expected no mutations for %d -> %d", tc.oldVersion, tc.newVersion)
			}
		})
	}
}

func TestRunSchemaMigrationsOrderingAndErrorPropagation(t *testing.T) {
	t.Run("runs only steps in (oldVersion, newVersion] ascending", func(t *testing.T) {
		var ran []uint
		steps := []schemaMigration{
			{version: 3, apply: func(SchemaTarget) error { ran = append(ran, 3); return nil }},
			{version: 1, apply: func(SchemaTarget) error { ran = append(ran, 1); return nil }},
			{version: 2, apply: func(SchemaTarget) error { ran = append(ran, 2); return nil }},
		}
		if err := runSchemaMigrations(newFakeSchemaTarget(), 1, 3, steps); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(ran, []uint{2, 3}) {
			t.Fatalf("ran = %v, want [2 3]", ran)
		}
	})

	t.Run("stops at failing step", func(t *testing.T) {
		var ran []uint
		boom := errors.New("boom")
		steps := []schemaMigration{
			{version: 1, apply: func(SchemaTarget) error { ran = append(ran, 1); return nil }},
			{version: 2, apply: func(SchemaTarget) error { ran = append(ran, 2); return boom }},
			{version: 3, apply: func(SchemaTarget) error { ran = append(ran, 3); return nil }},
		}
		err := runSchemaMigrations(newFakeSchemaTarget(), 0, 3, steps)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want wrapping %v", err, boom)
		}
		if !slices.Equal(ran, []uint{1, 2}) {
			t.Fatalf("ran = %v, want [1 2]", ran)
		}
	})

	t.Run("rejects nil target", func(t *testing.T) {
		if err := RunSchemaMigrations(nil, 0, IDBSchemaVersion); err == nil {
			t.Fatal("expected error for nil target")
		}
	})
}
