package syncstate

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestSyncedBaselineAuthoredBy(t *testing.T) {
	cases := []struct {
		name     string
		baseline *SyncedBaseline
		clientID string
		want     bool
	}{
		{"nil baseline", nil, "me", false},
		{"no write stamp", &SyncedBaseline{}, "me", false},
		{"stamp names this client", &SyncedBaseline{Write: &Stamp{Client: "me", Base: "r1"}}, "me", true},
		{"stamp names another client", &SyncedBaseline{Write: &Stamp{Client: "other"}}, "me", false},
		{"unknown client ID never matches", &SyncedBaseline{Write: &Stamp{Client: ""}}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.baseline.AuthoredBy(tc.clientID); got != tc.want {
				t.Fatalf("AuthoredBy(%q) = %v, want %v", tc.clientID, got, tc.want)
			}
		})
	}
}

// TestStampsRoundTripAndSurviveMigration covers db-design.md §6: the baseline's
// write stamp and the Drive versions' stamps persist through the store and a
// reload, MigrateFilePath keeps the baseline stamp, and a record stored without
// stamps reads back with nil ones.
func TestStampsRoundTripAndSurviveMigration(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	cache := NewCache(store)
	if err := cache.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}

	stamped := FileRecord{
		Path: "a.md",
		LastSynced: &SyncedBaseline{
			DriveFileID: "f1", LastSyncedRevisionID: "r2",
			Write: &Stamp{Client: "client-a", Base: "r1"},
		},
		DriveVersions: []DriveVersionState{{
			FileID: "f1", HeadRevisionID: "r3", Trashed: true, ExplicitlyTrashed: true,
			Write: &Stamp{Client: "client-b", Base: "r2"},
			Trash: &Stamp{Client: "client-c", Base: "r3"},
		}},
	}
	plain := FileRecord{Path: "b.md", LastSynced: &SyncedBaseline{DriveFileID: "f2"}, DriveVersions: []DriveVersionState{{FileID: "f2"}}}
	for _, rec := range []FileRecord{stamped, plain} {
		if err := cache.PutFile(ctx, rec); err != nil {
			t.Fatalf("PutFile(%s): %v", rec.Path, err)
		}
	}

	reloaded := NewCache(store)
	if err := reloaded.LoadAll(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, _ := reloaded.GetFile("a.md")
	if !reflect.DeepEqual(got.LastSynced.Write, stamped.LastSynced.Write) {
		t.Errorf("baseline Write = %+v, want %+v", got.LastSynced.Write, stamped.LastSynced.Write)
	}
	if !reflect.DeepEqual(got.DriveVersions, stamped.DriveVersions) {
		t.Errorf("DriveVersions = %+v, want %+v", got.DriveVersions, stamped.DriveVersions)
	}
	gotPlain, _ := reloaded.GetFile("b.md")
	if gotPlain.LastSynced.Write != nil || gotPlain.DriveVersions[0].Write != nil || gotPlain.DriveVersions[0].Trash != nil {
		t.Errorf("record stored without stamps reads back with some: %+v", gotPlain)
	}

	if err := reloaded.MigrateFilePath(ctx, "a.md", "moved/a.md", got); err != nil {
		t.Fatalf("MigrateFilePath: %v", err)
	}
	moved, _ := reloaded.GetFile("moved/a.md")
	if !reflect.DeepEqual(moved.LastSynced.Write, stamped.LastSynced.Write) {
		t.Errorf("after MigrateFilePath, baseline Write = %+v, want %+v", moved.LastSynced.Write, stamped.LastSynced.Write)
	}
}

// TestCachedStampsAreCopies checks that a caller changing a stamp in a record it
// got from the cache doesn't change the cached record.
func TestCachedStampsAreCopies(t *testing.T) {
	ctx := context.Background()
	cache := NewCache(NewMemoryStore())
	if err := cache.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	rec := FileRecord{
		Path:          "a.md",
		LastSynced:    &SyncedBaseline{DriveFileID: "f1", Write: &Stamp{Client: "c1"}},
		DriveVersions: []DriveVersionState{{FileID: "f1", Write: &Stamp{Client: "c1"}, Trash: &Stamp{Client: "c1"}}},
	}
	if err := cache.PutFile(ctx, rec); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	rec.LastSynced.Write.Client = "changed-by-caller"
	got, _ := cache.GetFile("a.md")
	got.LastSynced.Write.Client = "changed"
	got.DriveVersions[0].Write.Client = "changed"
	got.DriveVersions[0].Trash.Client = "changed"

	again, _ := cache.GetFile("a.md")
	if again.LastSynced.Write.Client != "c1" || again.DriveVersions[0].Write.Client != "c1" || again.DriveVersions[0].Trash.Client != "c1" {
		t.Fatalf("cached stamps changed through a caller's copy: %+v", again)
	}
}

// TestStampJSONShape pins the persisted field names (DB_VERSION stays 1, so a
// record written without stamps must still decode, and new fields are omitted
// when empty).
func TestStampJSONShape(t *testing.T) {
	raw, err := json.Marshal(SyncedBaseline{Write: &Stamp{Client: "c", Base: "r"}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if w, ok := m["write"].(map[string]any); !ok || w["client"] != "c" || w["base"] != "r" {
		t.Fatalf("baseline JSON = %s", raw)
	}

	raw, _ = json.Marshal(DriveVersionState{FileID: "f"})
	var dv map[string]any
	_ = json.Unmarshal(raw, &dv)
	for _, key := range []string{"write", "trash", "explicitlyTrashed"} {
		if _, present := dv[key]; present {
			t.Errorf("empty %s should be omitted: %s", key, raw)
		}
	}

	var old SyncedBaseline
	if err := json.Unmarshal([]byte(`{"driveFileId":"f","lastSyncedRevisionId":"r"}`), &old); err != nil || old.Write != nil {
		t.Fatalf("pre-stamp record: err=%v Write=%+v", err, old.Write)
	}
}
