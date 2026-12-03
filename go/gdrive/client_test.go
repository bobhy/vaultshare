package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"vaultshare/go/syncstate"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	tm := NewTokenManager(srv.Client(), &memorySecrets{token: "rt-1"}, srv.URL)
	tm.now = func() time.Time { return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC) }
	_, _ = tm.LoadFromSecrets(context.Background())
	// Pre-populate valid token on relay handler or let test handle /google/token/refresh.
	retry := RetryOptions{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
		Jitter:      func(_ time.Duration) time.Duration { return 0 },
	}
	client := NewClient(srv.Client(), tm, retry)
	client.SetEndpoints(srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3")
	return client, srv
}

func writeTokenRefresh(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"access_token":"tok-1","expires_in":3600}`))
}

func TestClientRetry401And429AndRevision404(t *testing.T) {
	ctx := context.Background()
	var getCalls atomic.Int32
	var refreshCalls atomic.Int32

	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/google/token/refresh":
			refreshCalls.Add(1)
			writeTokenRefresh(w)
		case r.URL.Path == "/drive/v3/files/f-1":
			n := getCalls.Add(1)
			if n == 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if n == 2 {
				http.Error(w, "rate limit", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"f-1","name":"Note.md","mimeType":"text/markdown","size":"5","headRevisionId":"r-9"}`))
		case r.URL.Path == "/drive/v3/files/f-1/revisions/rev-old":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	})

	meta, found, err := client.GetFileMeta(ctx, "f-1")
	if err != nil || !found || meta.HeadRevisionID != "r-9" {
		t.Fatalf("GetFileMeta = (%+v, %v, %v)", meta, found, err)
	}
	if refreshCalls.Load() != 2 {
		t.Fatalf("expected 2 token refreshes (initial + after 401), got %d", refreshCalls.Load())
	}

	revBytes, revFound, err := client.DownloadRevision(ctx, "f-1", "rev-old")
	if err != nil || revFound || revBytes != nil {
		t.Fatalf("DownloadRevision 404 = (%v, %v, %v)", revBytes, revFound, err)
	}
}

func TestCreateFileIdempotent409(t *testing.T) {
	ctx := context.Background()
	var genCalls atomic.Int32

	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.URL.Path == "/drive/v3/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"files":[]}`))
		case r.URL.Path == "/drive/v3/files/generateIds":
			genCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ids":["gen-id-1"]}`))
		case r.URL.Path == "/upload/drive/v3/files":
			// Simulate retried create after earlier timed-out success.
			http.Error(w, "duplicate id", http.StatusConflict)
		case r.URL.Path == "/drive/v3/files/gen-id-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"gen-id-1","name":"a.md","size":"5","headRevisionId":"r-1"}`))
		default:
			http.NotFound(w, r)
		}
	})

	created, err := client.CreateFile(ctx, "parent-1", "a.md", "text/markdown", 1700000000000, []byte("hello"), syncstate.Stamp{Client: "c1"})
	if err != nil {
		t.Fatalf("CreateFile 409 idempotent recovery failed: %v", err)
	}
	if created.ID != "gen-id-1" || genCalls.Load() != 1 {
		t.Fatalf("created = %+v, genCalls=%d", created, genCalls.Load())
	}
}

// TestChangesPaging: changes.list pages follow NextPageToken until
// NewStartPageToken. (Resumable uploads: upload_test.go.)
func TestChangesPaging(t *testing.T) {
	ctx := context.Background()
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/changes/startPageToken":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(startPageTokenResp{StartPageToken: "start-42"})
		case r.URL.Path == "/drive/v3/changes":
			pt := r.URL.Query().Get("pageToken")
			w.Header().Set("Content-Type", "application/json")
			if pt == "p1" {
				_ = json.NewEncoder(w).Encode(driveChangesResponse{
					NextPageToken: "p2",
					Changes:       []ChangeItem{{FileID: "f-1", File: &DriveFile{ID: "f-1", Name: "Note.md"}}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(driveChangesResponse{
				NewStartPageToken: "p3",
				Changes:           []ChangeItem{{FileID: "f-gone", Removed: true}},
			})
		default:
			http.NotFound(w, r)
		}
	})

	tok, err := client.GetStartPageToken(ctx)
	if err != nil || tok != "start-42" {
		t.Fatalf("GetStartPageToken = (%q, %v), want (start-42, nil)", tok, err)
	}

	first, err := client.ListChanges(ctx, "p1")
	if err != nil {
		t.Fatalf("ListChanges p1: %v", err)
	}
	if first.NextPageToken != "p2" || first.NewStartPageToken != "" || len(first.Changes) != 1 {
		t.Fatalf("first page = %+v, want one change and NextPageToken p2", first)
	}
	last, err := client.ListChanges(ctx, first.NextPageToken)
	if err != nil {
		t.Fatalf("ListChanges p2: %v", err)
	}
	if last.NextPageToken != "" || last.NewStartPageToken != "p3" || len(last.Changes) != 1 || !last.Changes[0].Removed {
		t.Fatalf("last page = %+v, want the removed change and NewStartPageToken p3", last)
	}
}

func TestLockCreateContextCancelAndEviction(t *testing.T) {
	client := NewClient(nil, nil, DefaultRetryOptions())

	unlock, err := client.lockCreate(context.Background(), "parent-1", "note.md")
	if err != nil {
		t.Fatalf("initial lockCreate: %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.lockCreate(cancelCtx, "parent-1", "note.md"); err == nil {
		t.Fatalf("expected canceled context to abort waiting lockCreate")
	}

	unlock()
	client.createMu.Lock()
	remaining := len(client.createLocks)
	client.createMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected createLocks entry evicted after unlock, got len=%d", remaining)
	}
}

func TestAccountIDAndUntrashFile(t *testing.T) {
	ctx := context.Background()
	var untrashBody string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.URL.Path == "/drive/v3/about" && r.Method == http.MethodGet:
			if got := r.URL.Query().Get("fields"); got != "user(permissionId)" {
				http.Error(w, "fields="+got, http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"user":{"permissionId":"perm-123"}}`))
		case r.URL.Path == "/drive/v3/files/f-9" && r.Method == http.MethodPatch:
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(r.Body)
			untrashBody = b.String()
			_, _ = w.Write([]byte(`{"id":"f-9","name":"n.md","trashed":false,"parents":["p-1"]}`))
		default:
			http.NotFound(w, r)
		}
	})

	t.Run("AccountID reads user.permissionId", func(t *testing.T) {
		id, err := client.AccountID(ctx)
		if err != nil || id != "perm-123" {
			t.Fatalf("AccountID = %q, %v; want perm-123", id, err)
		}
	})
	t.Run("UntrashFile patches trashed=false and returns metadata", func(t *testing.T) {
		meta, err := client.UntrashFile(ctx, "f-9")
		if err != nil {
			t.Fatalf("UntrashFile: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(untrashBody), &body); err != nil || body["trashed"] != false {
			t.Fatalf("expected {\"trashed\":false} body, got %q", untrashBody)
		}
		if meta.ID != "f-9" || meta.Trashed || meta.FirstParent() != "p-1" {
			t.Fatalf("unexpected metadata %+v", meta)
		}
	})
}
