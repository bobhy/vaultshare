package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vaultshare/go/syncstate"
)

func TestClientRetry401And429AndRevision404(t *testing.T) {
	ctx := context.Background()

	t.Run("retries 401 with refreshed token and retries 429", func(t *testing.T) {
		var getCalls atomic.Int32
		var authHeaders [3]string

		client, _, refreshCalls := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/drive/v3/files/f-1" {
				http.NotFound(w, r)
				return
			}
			n := getCalls.Add(1)
			if n <= 3 {
				authHeaders[n-1] = r.Header.Get("Authorization")
			}
			if n == 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if n == 2 {
				http.Error(w, "rate limit", http.StatusTooManyRequests)
				return
			}
			writeJSON(w, map[string]string{
				"id": "f-1", "name": "Note.md", "mimeType": "text/markdown", "size": "5", "headRevisionId": "r-9",
			})
		})

		meta, found, err := client.GetFileMeta(ctx, "f-1")
		if err != nil || !found || meta.HeadRevisionID != "r-9" {
			t.Fatalf("GetFileMeta = (%+v, %v, %v)", meta, found, err)
		}
		if refreshCalls.Load() != 2 {
			t.Fatalf("expected 2 token refreshes (initial + after 401), got %d", refreshCalls.Load())
		}
		if authHeaders[0] != "Bearer tok-1" || authHeaders[1] != "Bearer tok-2" || authHeaders[2] != "Bearer tok-2" {
			t.Fatalf("unexpected Authorization progression across retries: %v", authHeaders)
		}
	})

	t.Run("DownloadRevision 404 returns not found without error", func(t *testing.T) {
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/drive/v3/files/f-1/revisions/rev-old" && r.URL.Query().Get("alt") == "media" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			http.NotFound(w, r)
		})

		revBytes, revFound, err := client.DownloadRevision(ctx, "f-1", "rev-old")
		if err != nil || revFound || revBytes != nil {
			t.Fatalf("DownloadRevision 404 = (%v, %v, %v)", revBytes, revFound, err)
		}
	})
}

func TestCreateFileIdempotent409(t *testing.T) {
	ctx := context.Background()
	const helloMD5 = "5d41402abc4b2a76b9719d911017c592"

	t.Run("recovers when size and md5 match non-trashed file", func(t *testing.T) {
		var genCalls atomic.Int32
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/drive/v3/files":
				writeJSON(w, map[string]any{"files": []any{}})
			case r.URL.Path == "/drive/v3/files/generateIds":
				genCalls.Add(1)
				writeJSON(w, map[string]any{"ids": []string{"gen-id-1"}})
			case r.URL.Path == "/upload/drive/v3/files":
				// Simulate retried create after earlier timed-out success.
				http.Error(w, "duplicate id", http.StatusConflict)
			case r.URL.Path == "/drive/v3/files/gen-id-1":
				writeJSON(w, map[string]string{
					"id": "gen-id-1", "name": "a.md", "size": "5",
					"md5Checksum": helloMD5, "headRevisionId": "r-1",
				})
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
	})

	t.Run("recovers when md5 differs only by hex case", func(t *testing.T) {
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/drive/v3/files":
				writeJSON(w, map[string]any{"files": []any{}})
			case r.URL.Path == "/drive/v3/files/generateIds":
				writeJSON(w, map[string]any{"ids": []string{"gen-id-1"}})
			case r.URL.Path == "/upload/drive/v3/files":
				http.Error(w, "duplicate id", http.StatusConflict)
			case r.URL.Path == "/drive/v3/files/gen-id-1":
				writeJSON(w, map[string]string{
					"id": "gen-id-1", "name": "a.md", "size": "5",
					"md5Checksum": strings.ToUpper(helloMD5), "headRevisionId": "r-1",
				})
			default:
				http.NotFound(w, r)
			}
		})

		created, err := client.CreateFile(ctx, "parent-1", "a.md", "text/markdown", 1700000000000, []byte("hello"), syncstate.Stamp{Client: "c1"})
		if err != nil || created.ID != "gen-id-1" {
			t.Fatalf("CreateFile 409 uppercase md5 = (%+v, %v)", created, err)
		}
	})

	for _, tc := range []struct {
		name string
		meta map[string]any
	}{
		{
			name: "rejects same-size md5 mismatch",
			meta: map[string]any{"id": "gen-id-1", "name": "a.md", "size": "5", "md5Checksum": "00000000000000000000000000000000"},
		},
		{
			name: "rejects missing md5Checksum",
			meta: map[string]any{"id": "gen-id-1", "name": "a.md", "size": "5"},
		},
		{
			name: "rejects trashed file even when md5 matches",
			meta: map[string]any{"id": "gen-id-1", "name": "a.md", "size": "5", "md5Checksum": helloMD5, "trashed": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/drive/v3/files":
					writeJSON(w, map[string]any{"files": []any{}})
				case r.URL.Path == "/drive/v3/files/generateIds":
					writeJSON(w, map[string]any{"ids": []string{"gen-id-1"}})
				case r.URL.Path == "/upload/drive/v3/files":
					http.Error(w, "duplicate id", http.StatusConflict)
				case r.URL.Path == "/drive/v3/files/gen-id-1":
					writeJSON(w, tc.meta)
				default:
					http.NotFound(w, r)
				}
			})

			if _, err := client.CreateFile(ctx, "parent-1", "a.md", "text/markdown", 1700000000000, []byte("hello"), syncstate.Stamp{Client: "c1"}); err == nil {
				t.Fatalf("expected 409 recovery to fail for %s, got nil error", tc.name)
			}
		})
	}
}

// TestChangesPaging: changes.list pages follow NextPageToken until
// NewStartPageToken. (Resumable uploads: upload_test.go.)
func TestChangesPaging(t *testing.T) {
	ctx := context.Background()
	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/changes/startPageToken":
			writeJSON(w, startPageTokenResp{StartPageToken: "start-42"})
		case r.URL.Path == "/drive/v3/changes":
			q := r.URL.Query()
			if q.Get("includeRemoved") != "true" || q.Get("spaces") != "drive" {
				t.Errorf("changes.list missing expected query params: %s", r.URL.RawQuery)
			}
			pt := q.Get("pageToken")
			if pt == "p1" {
				writeJSON(w, driveChangesResponse{
					NextPageToken: "p2",
					Changes:       []ChangeItem{{FileID: "f-1", File: &DriveFile{ID: "f-1", Name: "Note.md"}}},
				})
				return
			}
			writeJSON(w, driveChangesResponse{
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
	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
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

func TestEnsureSyncRootAndFolderPath(t *testing.T) {
	ctx := context.Background()
	var created []string
	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "name='VaultShare'"):
				// Return two same-named folders to verify smallest-ID canonical pick.
				writeJSON(w, driveFileListResponse{Files: []DriveFile{
					{ID: "vs-z", Name: "VaultShare", MimeType: FolderMimeType},
					{ID: "vs-a", Name: "VaultShare", MimeType: FolderMimeType},
				}})
			case strings.Contains(q, "name='MyVault'"):
				writeJSON(w, driveFileListResponse{Files: []DriveFile{
					{ID: "root-1", Name: "MyVault", MimeType: FolderMimeType},
				}})
			case strings.Contains(q, "name='Docs'"):
				writeJSON(w, driveFileListResponse{Files: []DriveFile{
					{ID: "fld-docs", Name: "Docs", MimeType: FolderMimeType, ModifiedTime: "2026-11-01T00:00:00Z"},
				}})
			default:
				writeJSON(w, driveFileListResponse{})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode createFolder body: %v", err)
			}
			name, _ := body["name"].(string)
			created = append(created, name)
			writeJSON(w, DriveFile{
				ID:           "fld-created-" + name,
				Name:         name,
				MimeType:     FolderMimeType,
				ModifiedTime: "2026-11-02T00:00:00Z",
			})
		default:
			http.NotFound(w, r)
		}
	})

	t.Run("EnsureSyncRoot picks canonical smallest VaultShare ID", func(t *testing.T) {
		ids, err := client.EnsureSyncRoot(ctx, "MyVault")
		if err != nil {
			t.Fatalf("EnsureSyncRoot: %v", err)
		}
		if ids.VaultShareFolderID != "vs-a" || ids.RootFolderID != "root-1" {
			t.Fatalf("EnsureSyncRoot = %+v, want vs-a/root-1", ids)
		}
	})

	t.Run("FindSyncRoot finds canonical IDs without creating missing folders", func(t *testing.T) {
		var postCount int
		hasVaultShare := true
		hasSyncRoot := true
		roClient, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCount++
				t.Errorf("FindSyncRoot must never issue POST requests")
				http.Error(w, "unexpected POST", http.StatusMethodNotAllowed)
				return
			}
			if r.Method != http.MethodGet || r.URL.Path != "/drive/v3/files" {
				http.NotFound(w, r)
				return
			}
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "name='VaultShare'") && hasVaultShare:
				writeJSON(w, driveFileListResponse{Files: []DriveFile{
					{ID: "vs-z", Name: "VaultShare", MimeType: FolderMimeType},
					{ID: "vs-a", Name: "VaultShare", MimeType: FolderMimeType},
				}})
			case strings.Contains(q, "name='MyVault'") && hasSyncRoot:
				writeJSON(w, driveFileListResponse{Files: []DriveFile{
					{ID: "root-b", Name: "MyVault", MimeType: FolderMimeType},
					{ID: "root-a", Name: "MyVault", MimeType: FolderMimeType},
				}})
			default:
				writeJSON(w, driveFileListResponse{})
			}
		})

		ids, found, err := roClient.FindSyncRoot(ctx, "MyVault")
		if err != nil || !found || ids.VaultShareFolderID != "vs-a" || ids.RootFolderID != "root-a" {
			t.Fatalf("FindSyncRoot present = (%+v, %v, %v), want vs-a/root-a, true, nil", ids, found, err)
		}

		hasSyncRoot = false
		if ids, found, err = roClient.FindSyncRoot(ctx, "MyVault"); err != nil || found || ids != (SyncRootIDs{}) {
			t.Fatalf("FindSyncRoot missing sync root = (%+v, %v, %v), want zero/false/nil", ids, found, err)
		}

		hasVaultShare = false
		if ids, found, err = roClient.FindSyncRoot(ctx, "MyVault"); err != nil || found || ids != (SyncRootIDs{}) {
			t.Fatalf("FindSyncRoot missing VaultShare = (%+v, %v, %v), want zero/false/nil", ids, found, err)
		}
		if postCount != 0 {
			t.Fatalf("postCount = %d, want 0", postCount)
		}
	})

	t.Run("EnsureFolderPath returns existing and newly created segments", func(t *testing.T) {
		leafID, recs, err := client.EnsureFolderPath(ctx, "root-1", "Docs/Sub")
		if err != nil {
			t.Fatalf("EnsureFolderPath: %v", err)
		}
		if leafID != "fld-created-Sub" || len(recs) != 2 {
			t.Fatalf("leafID=%q recs=%+v", leafID, recs)
		}
		if recs[0].DriveFolderID != "fld-docs" || recs[0].Path != "Docs" || recs[1].Path != "Docs/Sub" {
			t.Fatalf("unexpected records: %+v", recs)
		}
		if len(created) != 1 || created[0] != "Sub" {
			t.Fatalf("created = %v, want [Sub]", created)
		}
	})
}

func TestListChildrenAndFindInParentsAndDownloadAndMove(t *testing.T) {
	ctx := context.Background()
	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			q := r.URL.Query().Get("q")
			pt := r.URL.Query().Get("pageToken")
			if strings.Contains(q, "'fld-1' in parents") && !strings.Contains(q, "name=") {
				if pt == "" {
					writeJSON(w, driveFileListResponse{
						NextPageToken: "pg-2",
						Files: []DriveFile{
							{ID: "sub-1", Name: "Sub", MimeType: FolderMimeType},
							{ID: "gdoc-1", Name: "Doc", MimeType: "application/vnd.google-apps.document"},
						},
					})
					return
				}
				writeJSON(w, driveFileListResponse{
					Files: []DriveFile{{ID: "file-1", Name: "a.md", MimeType: "text/markdown"}},
				})
				return
			}
			// FindInParents query
			writeJSON(w, driveFileListResponse{
				Files: []DriveFile{
					{ID: "file-1", Name: "a.md", MimeType: "text/markdown"},
					{ID: "gdoc-2", Name: "a.md", MimeType: "application/vnd.google-apps.spreadsheet"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/file-1":
			if r.URL.Query().Get("alt") != "media" {
				t.Errorf("DownloadFile missing alt=media: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte("file-bytes"))
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v3/files/file-1":
			q := r.URL.Query()
			if q.Get("addParents") != "p-new" || q.Get("removeParents") != "p-old" {
				t.Errorf("MoveRenameFile parents query = %s", r.URL.RawQuery)
			}
			writeJSON(w, DriveFile{ID: "file-1", Name: "renamed.md", Parents: []string{"p-new"}})
		default:
			http.NotFound(w, r)
		}
	})

	t.Run("ListChildren paginates and filters Google native docs", func(t *testing.T) {
		folders, files, err := client.ListChildren(ctx, "fld-1")
		if err != nil {
			t.Fatalf("ListChildren: %v", err)
		}
		if len(folders) != 1 || folders[0].ID != "sub-1" || len(files) != 1 || files[0].ID != "file-1" {
			t.Fatalf("folders=%+v files=%+v", folders, files)
		}
	})

	t.Run("FindInParents deduplicates across parents and filters native docs", func(t *testing.T) {
		got, err := client.FindInParents(ctx, []string{"p-1", "p-2"}, "a.md")
		if err != nil {
			t.Fatalf("FindInParents: %v", err)
		}
		if len(got) != 1 || got[0].ID != "file-1" {
			t.Fatalf("FindInParents = %+v, want [file-1]", got)
		}
	})

	t.Run("DownloadFile returns content", func(t *testing.T) {
		b, err := client.DownloadFile(ctx, "file-1")
		if err != nil || string(b) != "file-bytes" {
			t.Fatalf("DownloadFile = (%q, %v)", string(b), err)
		}
	})

	t.Run("MoveRenameFile sends parent diff and new name", func(t *testing.T) {
		moved, err := client.MoveRenameFile(ctx, "file-1", "p-new", "p-old", "renamed.md")
		if err != nil || moved.Name != "renamed.md" || moved.FirstParent() != "p-new" {
			t.Fatalf("MoveRenameFile = (%+v, %v)", moved, err)
		}
	})
}

func TestRetryClassificationAndBackoff(t *testing.T) {
	t.Run("isRetryableResponse", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
			want   bool
		}{
			{"429", http.StatusTooManyRequests, "", true},
			{"500", http.StatusInternalServerError, "", true},
			{"502", http.StatusBadGateway, "", true},
			{"503", http.StatusServiceUnavailable, "", true},
			{"504", http.StatusGatewayTimeout, "", true},
			{"403 rateLimitExceeded", http.StatusForbidden, `{"error":{"errors":[{"reason":"rateLimitExceeded"}]}}`, true},
			{"403 userRateLimitExceeded", http.StatusForbidden, `{"error":{"errors":[{"reason":"userRateLimitExceeded"}]}}`, true},
			{"403 other reason", http.StatusForbidden, `{"error":{"errors":[{"reason":"forbidden"}]}}`, false},
			{"400 bad request", http.StatusBadRequest, "", false},
			{"404 not found", http.StatusNotFound, "", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := isRetryableResponse(tc.status, []byte(tc.body)); got != tc.want {
					t.Fatalf("isRetryableResponse(%d) = %v, want %v", tc.status, got, tc.want)
				}
			})
		}
	})

	t.Run("403 rateLimitExceeded triggers retry in Client", func(t *testing.T) {
		var calls atomic.Int32
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/drive/v3/files/f-rl" {
				http.NotFound(w, r)
				return
			}
			if calls.Add(1) == 1 {
				writeDriveError(w, http.StatusForbidden, "userRateLimitExceeded", "slow down")
				return
			}
			writeJSON(w, DriveFile{ID: "f-rl", Name: "ok.md"})
		})
		got, found, err := client.GetFileMeta(context.Background(), "f-rl")
		if err != nil || !found || got.ID != "f-rl" || calls.Load() != 2 {
			t.Fatalf("got=(%+v, %v, %v) calls=%d", got, found, err, calls.Load())
		}
	})

	t.Run("parseRetryAfter and backoffDelay", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		if d, ok := parseRetryAfter("3.5", now); !ok || d != 3500*time.Millisecond {
			t.Fatalf("parseRetryAfter(3.5) = (%v, %v)", d, ok)
		}
		if d, ok := parseRetryAfter(now.Add(10*time.Second).Format(http.TimeFormat), now); !ok || d != 10*time.Second {
			t.Fatalf("parseRetryAfter(HTTP-date) = (%v, %v)", d, ok)
		}
		if _, ok := parseRetryAfter("not-a-date", now); ok {
			t.Fatal("expected invalid Retry-After rejected")
		}

		c := NewClient(nil, nil, RetryOptions{
			BaseDelay: 10 * time.Millisecond,
			MaxDelay:  25 * time.Millisecond,
			Jitter:    func(time.Duration) time.Duration { return 0 },
		})
		if got := c.backoffDelay(1, nil); got != 10*time.Millisecond {
			t.Fatalf("attempt 1 delay = %v, want 10ms", got)
		}
		if got := c.backoffDelay(2, nil); got != 20*time.Millisecond {
			t.Fatalf("attempt 2 delay = %v, want 20ms", got)
		}
		if got := c.backoffDelay(3, nil); got != 25*time.Millisecond {
			t.Fatalf("attempt 3 delay = %v, want capped 25ms", got)
		}
	})
}

func TestDriveHelpers(t *testing.T) {
	t.Run("IsNotFound", func(t *testing.T) {
		if !IsNotFound(&APIError{StatusCode: 404}) {
			t.Fatal("expected 404 APIError to match IsNotFound")
		}
		if IsNotFound(&APIError{StatusCode: 500}) {
			t.Fatal("expected 500 APIError not to match IsNotFound")
		}
	})

	t.Run("IsGoogleNativeDoc", func(t *testing.T) {
		if !IsGoogleNativeDoc("application/vnd.google-apps.document") {
			t.Fatal("expected Google Doc MIME type recognized")
		}
		if IsGoogleNativeDoc(FolderMimeType) || IsGoogleNativeDoc("text/markdown") {
			t.Fatal("folder and markdown must not be native docs")
		}
	})

	t.Run("escapeQueryLiteral and splitFolderPath", func(t *testing.T) {
		if got := escapeQueryLiteral(`a'b\c`); got != `a\'b\\c` {
			t.Fatalf("escapeQueryLiteral = %q", got)
		}
		if got := splitFolderPath("/a//b/c/"); len(got) != 3 || got[0] != "a" || got[2] != "c" {
			t.Fatalf("splitFolderPath = %v", got)
		}
	})
}

func TestDriveFileVersionAndAppPropertiesAndFields(t *testing.T) {
	ctx := context.Background()

	t.Run("unmarshals string, numeric, empty, and null version while preserving AppProperties", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantVer int64
		}{
			{"string version", `{"id":"f1","version":"42","appProperties":{"vsw":"c1","vsb":"r1","vsp_abcd1234":"1700000000:abc123"}}`, 42},
			{"numeric version", `{"id":"f1","version":7}`, 7},
			{"empty string version", `{"id":"f1","version":""}`, 0},
			{"null version", `{"id":"f1","version":null}`, 0},
			{"omitted version", `{"id":"f1"}`, 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var df DriveFile
				if err := json.Unmarshal([]byte(tc.payload), &df); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				if df.Version != tc.wantVer {
					t.Fatalf("Version = %d, want %d", df.Version, tc.wantVer)
				}
				if tc.name == "string version" {
					wantProps := map[string]string{"vsw": "c1", "vsb": "r1", "vsp_abcd1234": "1700000000:abc123"}
					if !reflect.DeepEqual(df.AppProperties, wantProps) {
						t.Fatalf("AppProperties = %#v, want %#v", df.AppProperties, wantProps)
					}
					if df.Write == nil || df.Write.Client != "c1" || df.Write.Base != "r1" {
						t.Fatalf("Write stamp = %+v", df.Write)
					}
				}
			})
		}
	})

	t.Run("fileFields includes version in GetFileMeta request", func(t *testing.T) {
		var gotFields string
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/drive/v3/files/f-1" {
				gotFields = r.URL.Query().Get("fields")
				writeJSON(w, map[string]any{"id": "f-1", "version": "9"})
				return
			}
			http.NotFound(w, r)
		})
		meta, found, err := client.GetFileMeta(ctx, "f-1")
		if err != nil || !found || meta.Version != 9 {
			t.Fatalf("GetFileMeta = (%+v, %v, %v)", meta, found, err)
		}
		if !strings.Contains(gotFields, "version") {
			t.Fatalf("fields = %q, want version included", gotFields)
		}
	})
}

func TestServerClockOffsetAndServerNow(t *testing.T) {
	ctx := context.Background()
	localNow := time.Date(2026, 12, 18, 22, 0, 0, 0, time.UTC)
	var dateHeader string

	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drive/v3/files/f-1" {
			if dateHeader != "" {
				w.Header().Set("Date", dateHeader)
			}
			writeJSON(w, map[string]any{"id": "f-1"})
			return
		}
		http.NotFound(w, r)
	})
	client.now = func() time.Time { return localNow }

	if off := client.ServerClockOffset(); off != 0 {
		t.Fatalf("initial ServerClockOffset = %v, want 0", off)
	}
	if got := client.ServerNow(); !got.Equal(localNow) {
		t.Fatalf("initial ServerNow = %v, want %v", got, localNow)
	}

	dateHeader = localNow.Add(45 * time.Second).Format(http.TimeFormat)
	if _, _, err := client.GetFileMeta(ctx, "f-1"); err != nil {
		t.Fatal(err)
	}
	if off := client.ServerClockOffset(); off != 45*time.Second {
		t.Fatalf("+45s offset = %v, want 45s", off)
	}
	if got := client.ServerNow(); !got.Equal(localNow.Add(45 * time.Second)) {
		t.Fatalf("ServerNow(+45s) = %v", got)
	}

	dateHeader = localNow.Add(-30 * time.Second).Format(http.TimeFormat)
	if _, _, err := client.GetFileMeta(ctx, "f-1"); err != nil {
		t.Fatal(err)
	}
	if off := client.ServerClockOffset(); off != -30*time.Second {
		t.Fatalf("-30s offset = %v, want -30s", off)
	}

	// Malformed Date leaves the last valid offset intact.
	dateHeader = "not-a-valid-date"
	if _, _, err := client.GetFileMeta(ctx, "f-1"); err != nil {
		t.Fatal(err)
	}
	if off := client.ServerClockOffset(); off != -30*time.Second {
		t.Fatalf("after malformed Date offset = %v, want -30s preserved", off)
	}
}

func TestPatchAppProperties(t *testing.T) {
	ctx := context.Background()
	strPtr := func(s string) *string { return &s }

	t.Run("serializes nil as JSON null and returns updated Version and AppProperties", func(t *testing.T) {
		var gotMethod, gotPath, gotFields string
		var gotBody map[string]any
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotFields = r.URL.Query().Get("fields")
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			writeJSON(w, map[string]any{
				"id":            "root-1",
				"version":       "12",
				"appProperties": map[string]string{"vsp_a": "100:h1", "vsp_keep": "99:"},
			})
		})

		updated, err := client.PatchAppProperties(ctx, "root-1", map[string]*string{
			"vsp_a":   strPtr("100:h1"),
			"vsp_old": nil,
		})
		if err != nil {
			t.Fatalf("PatchAppProperties: %v", err)
		}
		if gotMethod != http.MethodPatch || gotPath != "/drive/v3/files/root-1" {
			t.Fatalf("request = %s %s", gotMethod, gotPath)
		}
		if !strings.Contains(gotFields, "version") || !strings.Contains(gotFields, "appProperties") {
			t.Fatalf("fields = %q", gotFields)
		}
		wantProps := map[string]any{"vsp_a": "100:h1", "vsp_old": nil}
		if !reflect.DeepEqual(gotBody["appProperties"], wantProps) {
			t.Fatalf("sent appProperties = %#v, want %#v", gotBody["appProperties"], wantProps)
		}
		if updated.Version != 12 || updated.AppProperties["vsp_keep"] != "99:" || updated.AppProperties["vsp_a"] != "100:h1" {
			t.Fatalf("updated = %+v", updated)
		}
	})

	t.Run("enforces 124 UTF-8 byte boundary and validates inputs pre-flight", func(t *testing.T) {
		var calls atomic.Int32
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeJSON(w, map[string]any{"id": "root-1", "version": "2"})
		})

		// Exactly 124 ASCII bytes accepted (key=4, val=120).
		if _, err := client.PatchAppProperties(ctx, "root-1", map[string]*string{"k123": strPtr(strings.Repeat("a", 120))}); err != nil {
			t.Fatalf("124B ASCII rejected: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}

		// Invalid cases rejected with 0 additional HTTP requests.
		invalid := []struct {
			name   string
			fileID string
			props  map[string]*string
		}{
			{"empty fileID", "  ", map[string]*string{"k": strPtr("v")}},
			{"empty map", "root-1", map[string]*string{}},
			{"empty key", "root-1", map[string]*string{"": strPtr("v")}},
			{"125B ASCII", "root-1", map[string]*string{"k123": strPtr(strings.Repeat("a", 121))}},
			{"multi-byte UTF-8 > 124B", "root-1", map[string]*string{"k123": strPtr(strings.Repeat("é", 61))}}, // 4 + 122 = 126B
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := client.PatchAppProperties(ctx, tc.fileID, tc.props); !errors.Is(err, ErrInvalidAppProperty) {
					t.Fatalf("err = %v, want ErrInvalidAppProperty", err)
				}
			})
		}
		if calls.Load() != 1 {
			t.Fatalf("invalid patches sent HTTP requests: calls=%d, want 1", calls.Load())
		}
	})
}
