package gdrive

// Shared HTTP test helpers for gdrive tests.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeDriveError(w http.ResponseWriter, status int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": message,
			"errors":  []map[string]string{{"reason": reason, "message": message}},
		},
	})
}

func writeTokenRefresh(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"access_token":"tok-1","expires_in":3600}`))
}

// newTestClient creates a Client wired to an httptest.Server. Unless the test
// handles /google/token/refresh itself, default token refresh responses with
// incrementing tokens ("tok-1", "tok-2", ...) can be served by
// newTestClientWithAuth.
func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	tm := NewTokenManager(srv.Client(), &memorySecrets{token: "rt-1"}, srv.URL)
	tm.now = func() time.Time { return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC) }
	if _, err := tm.LoadFromSecrets(context.Background()); err != nil {
		t.Fatalf("LoadFromSecrets: %v", err)
	}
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

// newTestClientWithAuth wraps handler so /google/token/refresh is handled
// automatically with incrementing Bearer tokens ("tok-1", "tok-2", ...) and
// every Drive API request is verified to carry an Authorization: Bearer header.
func newTestClientWithAuth(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server, *atomic.Int32) {
	t.Helper()
	var refreshes atomic.Int32
	client, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/google/token/refresh" {
			n := refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600}`, n)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/drive/") || strings.HasPrefix(r.URL.Path, "/upload/") {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				t.Errorf("%s %s missing Bearer Authorization header", r.Method, r.URL.Path)
			}
		}
		handler(w, r)
	})
	return client, srv, &refreshes
}
