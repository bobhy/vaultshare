//go:build js && wasm

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"syscall/js"

	"github.com/hack-pad/go-indexeddb/idb"

	"vaultshare/go/syncstate"
)

const (
	idbSchemaVersion = 2
	storeFiles       = "files"
	storeFolders     = "folders"
	storeMeta        = "meta"
	indexDriveFileID = "byDriveFileId"
	indexFolderPath  = "byPath"
)

// idbStore implements syncstate.Store directly over browser window.indexedDB
// using github.com/hack-pad/go-indexeddb/idb.
type idbStore struct {
	mu      sync.Mutex
	dbName  string
	db      *idb.Database
	opening chan struct{}
	jsonVal js.Value
	objCtor js.Value
}

func newIDBStore(vaultID string) *idbStore {
	return &idbStore{
		dbName:  dbNameForVaultID(vaultID),
		jsonVal: js.Global().Get("JSON"),
		objCtor: js.Global().Get("Object"),
	}
}

func dbNameForVaultID(vaultID string) string {
	return "vaultshare-" + vaultID
}

func (s *idbStore) invalidateDB(bad *idb.Database) {
	s.mu.Lock()
	if s.db == bad {
		s.db = nil
	}
	s.mu.Unlock()
	if bad != nil {
		_ = bad.Close()
	}
}

func isClosedDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, idb.NewDOMException("InvalidStateError")) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalidstateerror") || strings.Contains(msg, "connection is closing")
}

// withDB runs fn against the cached IDB connection and reconnects once if the
// browser evicted or closed the underlying IndexedDB handle (e.g. iOS WebView).
func (s *idbStore) withDB(ctx context.Context, fn func(*idb.Database) error) error {
	db, err := s.openDB(ctx)
	if err != nil {
		return err
	}
	err = fn(db)
	if err == nil || ctx.Err() != nil || !isClosedDBError(err) {
		return err
	}
	s.invalidateDB(db)
	db, err = s.openDB(ctx)
	if err != nil {
		return err
	}
	return fn(db)
}

func (s *idbStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		err := s.db.Close()
		s.db = nil
		return err
	}
	return nil
}

// openDB single-flights factory.Open across concurrent callers so duplicate
// IDB connections never open simultaneously or trigger onblocked.
func (s *idbStore) openDB(ctx context.Context) (*idb.Database, error) {
	for {
		s.mu.Lock()
		if s.db != nil {
			db := s.db
			s.mu.Unlock()
			return db, nil
		}
		if s.opening != nil {
			ch := s.opening
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ch:
				continue
			}
		}
		ch := make(chan struct{})
		s.opening = ch
		dbName := s.dbName
		s.mu.Unlock()

		db, err := s.openDBOnce(ctx, dbName)

		s.mu.Lock()
		if err == nil && s.dbName == dbName {
			s.db = db
		} else if db != nil {
			_ = db.Close()
		}
		close(ch)
		s.opening = nil
		s.mu.Unlock()

		if err != nil {
			return nil, err
		}
		if s.dbName == dbName {
			return db, nil
		}
	}
}

func (s *idbStore) openDBOnce(ctx context.Context, dbName string) (*idb.Database, error) {
	rawIDB := js.Global().Get("indexedDB")
	if rawIDB.IsUndefined() || rawIDB.IsNull() {
		return nil, errors.New("window.indexedDB is unavailable")
	}
	factory, err := idb.WrapFactory(rawIDB)
	if err != nil || factory == nil {
		return nil, fmt.Errorf("window.indexedDB is unavailable: %w", err)
	}

	req, err := factory.Open(ctx, dbName, idbSchemaVersion, func(db *idb.Database, _ uint, _ uint) error {
		// Pre-1.0 schema upgrades cold-start all stores cleanly.
		names, namesErr := db.ObjectStoreNames()
		if namesErr != nil {
			return namesErr
		}
		for _, name := range names {
			if delErr := db.DeleteObjectStore(name); delErr != nil {
				return delErr
			}
		}

		filesOS, err := db.CreateObjectStore(storeFiles, idb.ObjectStoreOptions{
			KeyPath: js.ValueOf("path"),
		})
		if err != nil {
			return err
		}
		if _, err := filesOS.CreateIndex(indexDriveFileID, js.ValueOf("driveFileIds"), idb.IndexOptions{
			Unique:     false,
			MultiEntry: true,
		}); err != nil {
			return err
		}

		foldersOS, err := db.CreateObjectStore(storeFolders, idb.ObjectStoreOptions{
			KeyPath: js.ValueOf("driveFolderId"),
		})
		if err != nil {
			return err
		}
		if _, err := foldersOS.CreateIndex(indexFolderPath, js.ValueOf("path"), idb.IndexOptions{
			Unique: false,
		}); err != nil {
			return err
		}

		if _, err := db.CreateObjectStore(storeMeta, idb.ObjectStoreOptions{
			KeyPath: js.ValueOf("key"),
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("open IndexedDB %q: %w", dbName, err)
	}
	db, err := req.Await(ctx)
	if err != nil {
		if db != nil {
			_ = db.Close()
		}
		return nil, fmt.Errorf("await IndexedDB %q open: %w", dbName, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = db.Close()
		return nil, ctxErr
	}
	return db, nil
}

func (s *idbStore) marshalJS(v any) (js.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return js.Undefined(), err
	}
	return s.jsonVal.Call("parse", string(raw)), nil
}

type metaRow struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func (s *idbStore) LoadAll(ctx context.Context) (*syncstate.Snapshot, error) {
	var snap *syncstate.Snapshot
	err := s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadOnly, storeFiles, storeFolders, storeMeta)
		if err != nil {
			return err
		}

		filesOS, err := tx.ObjectStore(storeFiles)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		foldersOS, err := tx.ObjectStore(storeFolders)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		metaOS, err := tx.ObjectStore(storeMeta)
		if err != nil {
			_ = tx.Abort()
			return err
		}

		// Queue all three GetAll requests synchronously, then await transaction completion.
		filesReq, err := filesOS.GetAll()
		if err != nil {
			_ = tx.Abort()
			return err
		}
		foldersReq, err := foldersOS.GetAll()
		if err != nil {
			_ = tx.Abort()
			return err
		}
		metaReq, err := metaOS.GetAll()
		if err != nil {
			_ = tx.Abort()
			return err
		}

		if err := tx.Await(ctx); err != nil {
			return err
		}

		filesVal, err := filesReq.Request.Result()
		if err != nil {
			return err
		}
		foldersVal, err := foldersReq.Request.Result()
		if err != nil {
			return err
		}
		metaVal, err := metaReq.Request.Result()
		if err != nil {
			return err
		}

		loaded := &syncstate.Snapshot{
			Meta: make(map[string]json.RawMessage),
		}
		if !filesVal.IsUndefined() && !filesVal.IsNull() && filesVal.Length() > 0 {
			raw := s.jsonVal.Call("stringify", filesVal).String()
			if err := json.Unmarshal([]byte(raw), &loaded.Files); err != nil {
				return fmt.Errorf("decode files from IndexedDB: %w", err)
			}
		}
		if !foldersVal.IsUndefined() && !foldersVal.IsNull() && foldersVal.Length() > 0 {
			raw := s.jsonVal.Call("stringify", foldersVal).String()
			if err := json.Unmarshal([]byte(raw), &loaded.Folders); err != nil {
				return fmt.Errorf("decode folders from IndexedDB: %w", err)
			}
		}
		if !metaVal.IsUndefined() && !metaVal.IsNull() && metaVal.Length() > 0 {
			raw := s.jsonVal.Call("stringify", metaVal).String()
			var rows []metaRow
			if err := json.Unmarshal([]byte(raw), &rows); err != nil {
				return fmt.Errorf("decode meta from IndexedDB: %w", err)
			}
			for _, r := range rows {
				loaded.Meta[r.Key] = r.Value
			}
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

func (s *idbStore) PutFile(ctx context.Context, rec syncstate.FileRecord) error {
	syncstate.NormalizeFileRecord(&rec)
	recJS, err := s.marshalJS(rec)
	if err != nil {
		return err
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFiles)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeFiles)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Put(recJS); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) DeleteFile(ctx context.Context, path string) error {
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFiles)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeFiles)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Delete(js.ValueOf(path)); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) MigrateFilePath(ctx context.Context, oldPath, newPath string, updated syncstate.FileRecord) error {
	updated.Path = newPath
	syncstate.NormalizeFileRecord(&updated)
	recJS, err := s.marshalJS(updated)
	if err != nil {
		return err
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFiles)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeFiles)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Delete(js.ValueOf(oldPath)); err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Put(recJS); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) PutFolders(ctx context.Context, folders []syncstate.FolderRecord) error {
	if len(folders) == 0 {
		return nil
	}
	jsVals := make([]js.Value, len(folders))
	for i, f := range folders {
		v, err := s.marshalJS(f)
		if err != nil {
			return err
		}
		jsVals[i] = v
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFolders)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeFolders)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		for _, v := range jsVals {
			if _, err := os.Put(v); err != nil {
				_ = tx.Abort()
				return err
			}
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) DeleteFolder(ctx context.Context, driveFolderID string) error {
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFolders)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeFolders)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Delete(js.ValueOf(driveFolderID)); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) PutMeta(ctx context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	rowJS, err := s.marshalJS(metaRow{Key: key, Value: raw})
	if err != nil {
		return err
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeMeta)
		if err != nil {
			return err
		}
		os, err := tx.ObjectStore(storeMeta)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := os.Put(rowJS); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

func (s *idbStore) ResetSyncScope(ctx context.Context) error {
	sessRaw, err := json.Marshal(syncstate.DefaultSessionMeta(false))
	if err != nil {
		return err
	}
	sessJS, err := s.marshalJS(metaRow{Key: syncstate.MetaKeySession, Value: sessRaw})
	if err != nil {
		return err
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFiles, storeFolders, storeMeta)
		if err != nil {
			return err
		}
		filesOS, err := tx.ObjectStore(storeFiles)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		foldersOS, err := tx.ObjectStore(storeFolders)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		metaOS, err := tx.ObjectStore(storeMeta)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := filesOS.Clear(); err != nil {
			_ = tx.Abort()
			return err
		}
		if _, err := foldersOS.Clear(); err != nil {
			_ = tx.Abort()
			return err
		}
		for _, k := range syncstate.ResetSyncScopeMetaKeys {
			if k == syncstate.MetaKeySession {
				continue
			}
			if _, err := metaOS.Delete(js.ValueOf(k)); err != nil {
				_ = tx.Abort()
				return err
			}
		}
		if _, err := metaOS.Put(sessJS); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}

// ClearAll clears files and folders, deletes the meta rows in
// syncstate.ClearAllMetaKeys (keeping driveAccount), and seeds
// meta["session"] = {State: "pending", ForcePrompt: true} all in one transaction.
func (s *idbStore) ClearAll(ctx context.Context) error {
	sessRaw, err := json.Marshal(syncstate.DefaultSessionMeta(true))
	if err != nil {
		return err
	}
	sessJS, err := s.marshalJS(metaRow{Key: syncstate.MetaKeySession, Value: sessRaw})
	if err != nil {
		return err
	}
	return s.withDB(ctx, func(db *idb.Database) error {
		tx, err := db.Transaction(idb.TransactionReadWrite, storeFiles, storeFolders, storeMeta)
		if err != nil {
			return err
		}
		for _, name := range []string{storeFiles, storeFolders} {
			os, err := tx.ObjectStore(name)
			if err != nil {
				_ = tx.Abort()
				return err
			}
			if _, err := os.Clear(); err != nil {
				_ = tx.Abort()
				return err
			}
		}
		metaOS, err := tx.ObjectStore(storeMeta)
		if err != nil {
			_ = tx.Abort()
			return err
		}
		for _, k := range syncstate.ClearAllMetaKeys {
			if k == syncstate.MetaKeySession {
				continue
			}
			if _, err := metaOS.Delete(js.ValueOf(k)); err != nil {
				_ = tx.Abort()
				return err
			}
		}
		if _, err := metaOS.Put(sessJS); err != nil {
			_ = tx.Abort()
			return err
		}
		return tx.Await(ctx)
	})
}
