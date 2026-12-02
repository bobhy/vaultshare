package syncengine

import (
	"context"
	"crypto/rand"
	"fmt"

	"vaultshare/go/syncstate"
)

// This file builds the stamps the engine sends with every Drive write and trash
// (dev-docs/sync-engine-design.md §7). Stamps are only written here; nothing
// reads them back yet (rewrite plan P2.7; interpretation comes in Phase 5).

// ensureClientID creates this vault's client identity the first time the engine
// starts, and again after ClearAllState removed it. ResetSyncScope keeps it: it
// is how this client recognizes its own uploads in Drive stamps.
func (e *Engine) ensureClientID(ctx context.Context) error {
	if e.cache.ClientID().ID != "" {
		return nil
	}
	id, err := newClientID()
	if err != nil {
		return err
	}
	return e.cache.PutClientID(ctx, syncstate.ClientIDMeta{ID: id})
}

// newClientID returns a random RFC 4122 version 4 UUID: 36 bytes, well inside
// Drive's appProperties limit.
func newClientID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate client ID: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// stamp returns a stamp from this client naming base as the revision the change
// started from. An empty client ID makes the Drive client reject the request
// rather than send an anonymous write.
func (e *Engine) stamp(base string) syncstate.Stamp {
	return syncstate.Stamp{Client: e.cache.ClientID().ID, Base: base}
}

// baselineStamp stamps an upload of relPath's local content with the revision
// that content was edited from: the path's synced baseline ("" when none).
func (e *Engine) baselineStamp(relPath string) syncstate.Stamp {
	rec, ok := e.cache.GetFile(relPath)
	if !ok || rec.LastSynced == nil {
		return e.stamp("")
	}
	return e.stamp(rec.LastSynced.LastSyncedRevisionID)
}

// trashStampFor stamps a trash of driveFileID with the last revision this client
// saw for it, from the path's baseline or Drive versions ("" when unknown, as for
// folders, which have no revisions).
func (e *Engine) trashStampFor(driveFileID string) syncstate.Stamp {
	rec, ok := e.cache.GetFileByDriveID(driveFileID)
	if !ok {
		return e.stamp("")
	}
	for _, v := range rec.DriveVersions {
		if v.FileID == driveFileID && v.HeadRevisionID != "" {
			return e.stamp(v.HeadRevisionID)
		}
	}
	if rec.LastSynced != nil && rec.LastSynced.DriveFileID == driveFileID {
		return e.stamp(rec.LastSynced.LastSyncedRevisionID)
	}
	return e.stamp("")
}
