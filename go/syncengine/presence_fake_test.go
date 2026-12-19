package syncengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
)

func TestFakeDrivePatchAppPropertiesV7Semantics(t *testing.T) {
	ctx := context.Background()
	strPtr := func(s string) *string { return &s }

	d := newFakeDrive()
	d.recordFeed = true
	tok, err := d.GetStartPageToken(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Merge preserves sibling keys and bumps Version monotonically.
	f1, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"vsp_c1": strPtr("100:h1")})
	if err != nil {
		t.Fatalf("first patch: %v", err)
	}
	if f1.Version != 2 || f1.AppProperties["vsp_c1"] != "100:h1" {
		t.Fatalf("f1 = %+v", f1)
	}
	f2, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"vsp_c2": strPtr("101:h2")})
	if err != nil {
		t.Fatalf("second patch: %v", err)
	}
	if f2.Version != 3 || f2.AppProperties["vsp_c1"] != "100:h1" || f2.AppProperties["vsp_c2"] != "101:h2" {
		t.Fatalf("f2 = %+v", f2)
	}

	// Selective nil delete removes only the targeted key.
	f3, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"vsp_c1": nil})
	if err != nil {
		t.Fatalf("nil delete: %v", err)
	}
	if f3.Version != 4 || f3.AppProperties["vsp_c2"] != "101:h2" {
		t.Fatalf("f3 = %+v", f3)
	}
	if _, exists := f3.AppProperties["vsp_c1"]; exists {
		t.Fatalf("vsp_c1 was not deleted: %#v", f3.AppProperties)
	}

	// Drain feed and verify a no-op patch still bumps Version and emits a feed entry (V7 #5).
	page, err := d.ListChanges(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	tok = page.NewStartPageToken
	f4, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"vsp_c2": strPtr("101:h2")})
	if err != nil {
		t.Fatalf("no-op patch: %v", err)
	}
	if f4.Version != 5 {
		t.Fatalf("no-op version = %d, want 5", f4.Version)
	}
	page, err = d.ListChanges(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 1 || page.Changes[0].FileID != d.rootID || page.Changes[0].File.Version != 5 {
		t.Fatalf("expected root feed entry for no-op patch, got %+v", page.Changes)
	}

	// Pre-flight 124-byte limit rejection.
	if _, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"vsp_long": strPtr(strings.Repeat("x", 120))}); !errors.Is(err, gdrive.ErrInvalidAppProperty) {
		t.Fatalf("128B err = %v, want ErrInvalidAppProperty", err)
	}

	// Fill to 30 keys, verify 31st fails with HTTP 403, and atomic prune+insert succeeds.
	fill := make(map[string]*string, gdrive.MaxAppPropertyKeys-1)
	for i := 1; i < gdrive.MaxAppPropertyKeys; i++ {
		fill[fmt.Sprintf("k%02d", i)] = strPtr("1")
	}
	fFull, err := d.PatchAppProperties(ctx, d.rootID, fill)
	if err != nil || len(fFull.AppProperties) != gdrive.MaxAppPropertyKeys {
		t.Fatalf("fill to 30: len=%d err=%v", len(fFull.AppProperties), err)
	}
	if _, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"k31": strPtr("1")}); err == nil {
		t.Fatal("expected 31st key to fail with 403")
	} else {
		var apiErr *gdrive.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 403 {
			t.Fatalf("31st key err = %v, want 403 APIError", err)
		}
	}
	fPruned, err := d.PatchAppProperties(ctx, d.rootID, map[string]*string{"k01": nil, "k31": strPtr("1")})
	if err != nil {
		t.Fatalf("atomic prune+insert: %v", err)
	}
	if len(fPruned.AppProperties) != gdrive.MaxAppPropertyKeys || fPruned.AppProperties["k31"] != "1" {
		t.Fatalf("after atomic prune+insert: len=%d props=%#v", len(fPruned.AppProperties), fPruned.AppProperties)
	}
	if _, exists := fPruned.AppProperties["k01"]; exists {
		t.Fatal("k01 should have been pruned")
	}
}
