package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memorySecrets struct {
	token string
	saves int
}

func (m *memorySecrets) LoadRefreshToken(_ context.Context) (string, error) {
	return m.token, nil
}

func (m *memorySecrets) SaveRefreshToken(_ context.Context, tok string) error {
	m.token = tok
	m.saves++
	return nil
}

func TestNewTokenManagerDefaultRelayBaseURL(t *testing.T) {
	tm := NewTokenManager(nil, nil, "  ")
	if tm.relayBaseURL != DefaultRelayBaseURL {
		t.Fatalf("relayBaseURL = %q, want %q", tm.relayBaseURL, DefaultRelayBaseURL)
	}
	if tm.relayBaseURL != "https://vaultshare-auth.bob-hyman.workers.dev" {
		t.Fatalf("DefaultRelayBaseURL = %q, want V2 vaultshare-auth URL", tm.relayBaseURL)
	}
}

func TestTokenManagerRefreshRotationAndLogout(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var req tokenRefreshRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := tokenRefreshResponse{
			AccessToken: "acc-" + req.RefreshToken,
			ExpiresIn:   3600,
		}
		if n == 1 {
			resp.RefreshToken = "rt-rotated"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	secrets := &memorySecrets{token: "rt-initial"}
	tm := NewTokenManager(srv.Client(), secrets, srv.URL)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	tm.now = func() time.Time { return now }

	ok, err := tm.LoadFromSecrets(ctx)
	if err != nil || !ok {
		t.Fatalf("LoadFromSecrets = (%v, %v)", ok, err)
	}

	tok, err := tm.AccessToken(ctx)
	if err != nil || tok != "acc-rt-initial" {
		t.Fatalf("AccessToken = (%q, %v)", tok, err)
	}
	if secrets.token != "rt-rotated" {
		t.Fatalf("rotated secret not saved: got %q", secrets.token)
	}

	// Subsequent call within window uses cached token without hitting relay.
	tok2, err := tm.AccessToken(ctx)
	if err != nil || tok2 != tok || calls.Load() != 1 {
		t.Fatalf("cached AccessToken = (%q, %v, calls=%d)", tok2, err, calls.Load())
	}

	// Logout clears local secret only without network calls.
	if err := tm.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if secrets.token != "" || tm.HasRefreshToken() || calls.Load() != 1 {
		t.Fatalf("Logout state mismatch: secret=%q has=%v calls=%d", secrets.token, tm.HasRefreshToken(), calls.Load())
	}
}

func TestTokenManagerCooldownOnAuthRejection(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	tm := NewTokenManager(srv.Client(), &memorySecrets{}, srv.URL)
	_ = tm.SetRefreshToken(ctx, "bad-rt")

	if _, err := tm.AccessToken(ctx); !IsAuthError(err) {
		t.Fatalf("expected AuthError, got %v", err)
	}
	if _, err := tm.AccessToken(ctx); !IsAuthError(err) || calls.Load() != 1 {
		t.Fatalf("expected cooldown to suppress second relay call; calls=%d err=%v", calls.Load(), err)
	}
}

// TestRefreshReplacedByLoginMidway (remediation B2.8): a login while a refresh
// with the old token is in flight wins. The old refresh's rotated token isn't
// saved over the new one, its auth failure doesn't put the new login in the
// cooldown, and the caller gets an access token for the new login.
func TestRefreshReplacedByLoginMidway(t *testing.T) {
	cases := []struct {
		name string
		// old answers the refresh made with the old token.
		old func(w http.ResponseWriter)
	}{
		{"old refresh rotates its token", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenRefreshResponse{AccessToken: "acc-old", ExpiresIn: 3600, RefreshToken: "rt-old-rotated"})
		}},
		{"old refresh is rejected", func(w http.ResponseWriter) {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			started, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req tokenRefreshRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.RefreshToken == "rt-old" {
					close(started)
					<-release
					tc.old(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tokenRefreshResponse{AccessToken: "acc-" + req.RefreshToken, ExpiresIn: 3600})
			}))
			defer srv.Close()

			secrets := &lockedSecrets{token: "rt-old"}
			tm := NewTokenManager(srv.Client(), secrets, srv.URL)
			if _, err := tm.LoadFromSecrets(ctx); err != nil {
				t.Fatal(err)
			}
			type result struct {
				tok string
				err error
			}
			done := make(chan result, 1)
			go func() {
				tok, err := tm.AccessToken(ctx)
				done <- result{tok, err}
			}()
			<-started
			if err := tm.SetRefreshToken(ctx, "rt-new"); err != nil {
				t.Fatal(err)
			}
			close(release)
			got := <-done

			if got.err != nil || got.tok != "acc-rt-new" {
				t.Fatalf("AccessToken = (%q, %v), want the new login's token", got.tok, got.err)
			}
			if saved := secrets.get(); saved != "rt-new" {
				t.Fatalf("saved refresh token %q, want the new login's rt-new", saved)
			}
			if tok, err := tm.AccessToken(ctx); err != nil || tok != "acc-rt-new" {
				t.Fatalf("next AccessToken = (%q, %v): the new login is in the failure cooldown", tok, err)
			}
		})
	}
}

// lockedSecrets is memorySecrets safe for the concurrent saves of a login and
// a refresh. saveErr, when set, fails every save; afterRead, when set, runs
// inside a load after the token was read (to hold the load there).
type lockedSecrets struct {
	mu        sync.Mutex
	token     string
	saveErr   error
	afterRead func()
}

func (s *lockedSecrets) LoadRefreshToken(_ context.Context) (string, error) {
	s.mu.Lock()
	tok, hook := s.token, s.afterRead
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return tok, nil
}

func (s *lockedSecrets) SaveRefreshToken(_ context.Context, tok string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	s.token = tok
	return nil
}

func (s *lockedSecrets) get() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// rotatingRelay answers every refresh with an access token for the refresh
// token sent and rotates rt-old to rt-rotated; hold, when set, is waited on
// before answering (after closing started) so a test can act mid-refresh.
func rotatingRelay(t *testing.T, started, hold chan struct{}) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req tokenRefreshRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if hold != nil {
			close(started)
			<-hold
		}
		resp := tokenRefreshResponse{AccessToken: "acc-" + req.RefreshToken, ExpiresIn: 3600}
		if req.RefreshToken == "rt-old" {
			resp.RefreshToken = "rt-rotated"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestRotatedTokenKeptWhenSaveFails: Google has retired the old refresh token
// once it rotates, so a rotated token that can't be saved is still used; the
// save error is returned (logged) and the access token stays cached.
func TestRotatedTokenKeptWhenSaveFails(t *testing.T) {
	ctx := context.Background()
	srv, calls := rotatingRelay(t, nil, nil)
	secrets := &lockedSecrets{token: "rt-old"}
	tm := NewTokenManager(srv.Client(), secrets, srv.URL)
	if _, err := tm.LoadFromSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	secrets.mu.Lock()
	secrets.saveErr = errors.New("secret storage unavailable")
	secrets.mu.Unlock()

	if _, err := tm.AccessToken(ctx); err == nil || !strings.Contains(err.Error(), "persist rotated refresh token") {
		t.Fatalf("AccessToken err = %v, want the save failure reported", err)
	}
	tm.mu.Lock()
	inMemory := tm.refreshToken
	tm.mu.Unlock()
	if inMemory != "rt-rotated" {
		t.Fatalf("refresh token in memory %q, want the rotated one", inMemory)
	}
	if tok, err := tm.AccessToken(ctx); err != nil || tok != "acc-rt-old" || calls.Load() != 1 {
		t.Fatalf("next AccessToken = (%q, %v) after %d relay calls, want the cached token and no new refresh", tok, err, calls.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestLoadFromSecretsDuringRotation: a load that read the token just before a
// rotation was saved can't leave the old token in memory: memory and storage
// end up holding the same token.
func TestLoadFromSecretsDuringRotation(t *testing.T) {
	ctx := context.Background()
	relayStarted, relayHold := make(chan struct{}), make(chan struct{})
	httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var req tokenRefreshRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		close(relayStarted)
		<-relayHold
		body, _ := json.Marshal(tokenRefreshResponse{
			AccessToken:  "acc-" + req.RefreshToken,
			ExpiresIn:    3600,
			RefreshToken: "rt-rotated",
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}
	secrets := &lockedSecrets{token: "rt-old"}
	tm := NewTokenManager(httpClient, secrets, "https://relay.test")
	if _, err := tm.LoadFromSecrets(ctx); err != nil {
		t.Fatal(err)
	}

	refreshed := make(chan struct{})
	go func() {
		_, _ = tm.AccessToken(ctx)
		close(refreshed)
	}()
	<-relayStarted

	loadRead, loadHold, loaded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	secrets.mu.Lock()
	secrets.afterRead = func() {
		close(loadRead)
		<-loadHold
	}
	secrets.mu.Unlock()
	go func() {
		_, _ = tm.LoadFromSecrets(ctx)
		close(loaded)
	}()
	<-loadRead // the load has read rt-old

	close(relayHold) // the rotation arrives while the load is in progress
	select {
	case <-refreshed: // only without persistMu ordering: the rotation lands first
		t.Fatalf("rotation completed while LoadFromSecrets still held persistMu")
	case <-time.After(15 * time.Millisecond): // ordered: finishRefresh waits for LoadFromSecrets
	}
	close(loadHold)
	<-loaded
	<-refreshed

	tm.mu.Lock()
	inMemory := tm.refreshToken
	tm.mu.Unlock()
	if stored := secrets.get(); inMemory != stored {
		t.Fatalf("refresh token in memory %q, in storage %q; want the same", inMemory, stored)
	}
}

func TestTokenManagerSingleFlightAndProactiveRefresh(t *testing.T) {
	t.Run("concurrent callers coalesce into one relay call and honor caller cancellation", func(t *testing.T) {
		var calls atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenRefreshResponse{AccessToken: "acc-shared", ExpiresIn: 3600})
		}))
		defer srv.Close()

		tm := NewTokenManager(srv.Client(), &lockedSecrets{token: "rt-1"}, srv.URL)
		if _, err := tm.LoadFromSecrets(context.Background()); err != nil {
			t.Fatal(err)
		}

		const workers = 4
		results := make(chan string, workers)
		errs := make(chan error, workers)
		for range workers {
			go func() {
				tok, err := tm.AccessToken(context.Background())
				if err != nil {
					errs <- err
					return
				}
				results <- tok
			}()
		}

		<-started
		// A waiter whose context cancels exits promptly without failing the other waiters.
		waitCtx, cancelWait := context.WithCancel(context.Background())
		waitErr := make(chan error, 1)
		go func() {
			_, err := tm.AccessToken(waitCtx)
			waitErr <- err
		}()
		cancelWait()
		if err := <-waitErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
		}

		close(release)
		for range workers {
			select {
			case err := <-errs:
				t.Fatalf("AccessToken worker failed: %v", err)
			case tok := <-results:
				if tok != "acc-shared" {
					t.Fatalf("AccessToken = %q, want acc-shared", tok)
				}
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("relay calls = %d, want 1", calls.Load())
		}
	})

	t.Run("refreshes proactively inside 60s expiry window", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			tok := "acc-1"
			if n > 1 {
				tok = "acc-2"
			}
			_ = json.NewEncoder(w).Encode(tokenRefreshResponse{AccessToken: tok, ExpiresIn: 3600})
		}))
		defer srv.Close()

		var nowMu sync.Mutex
		now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
		tm := NewTokenManager(srv.Client(), &lockedSecrets{token: "rt-1"}, srv.URL)
		tm.now = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		if _, err := tm.LoadFromSecrets(context.Background()); err != nil {
			t.Fatal(err)
		}

		tok, err := tm.AccessToken(context.Background())
		if err != nil || tok != "acc-1" {
			t.Fatalf("initial AccessToken = (%q, %v)", tok, err)
		}

		// 61s before expiry: still outside proactiveRefreshWindow -> cached.
		nowMu.Lock()
		now = now.Add(3539 * time.Second)
		nowMu.Unlock()
		tok, err = tm.AccessToken(context.Background())
		if err != nil || tok != "acc-1" || calls.Load() != 1 {
			t.Fatalf("outside proactive window: (%q, %v, calls=%d)", tok, err, calls.Load())
		}

		// 59s before expiry: inside proactiveRefreshWindow -> refreshes.
		nowMu.Lock()
		now = now.Add(2 * time.Second)
		nowMu.Unlock()
		tok, err = tm.AccessToken(context.Background())
		if err != nil || tok != "acc-2" || calls.Load() != 2 {
			t.Fatalf("inside proactive window: (%q, %v, calls=%d)", tok, err, calls.Load())
		}
	})
}

func TestTokenManagerUnauthenticatedAndCooldownExpiry(t *testing.T) {
	ctx := context.Background()

	t.Run("missing refresh token returns AuthError without network call", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		defer srv.Close()

		tm := NewTokenManager(srv.Client(), &lockedSecrets{}, srv.URL)
		if _, err := tm.AccessToken(ctx); !IsAuthError(err) {
			t.Fatalf("expected AuthError, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("relay calls = %d, want 0", calls.Load())
		}
	})

	t.Run("retries relay once 60s auth cooldown expires", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenRefreshResponse{AccessToken: "acc-recovered", ExpiresIn: 3600})
		}))
		defer srv.Close()

		now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
		tm := NewTokenManager(srv.Client(), &lockedSecrets{}, srv.URL)
		tm.now = func() time.Time { return now }
		if err := tm.SetRefreshToken(ctx, "rt-1"); err != nil {
			t.Fatal(err)
		}

		if _, err := tm.AccessToken(ctx); !IsAuthError(err) {
			t.Fatalf("expected AuthError on first call, got %v", err)
		}
		// Still in cooldown at +59s.
		now = now.Add(59 * time.Second)
		if _, err := tm.AccessToken(ctx); !IsAuthError(err) || calls.Load() != 1 {
			t.Fatalf("expected cooldown at +59s, calls=%d err=%v", calls.Load(), err)
		}
		// Cooldown elapsed at +61s -> retries and succeeds.
		now = now.Add(2 * time.Second)
		tok, err := tm.AccessToken(ctx)
		if err != nil || tok != "acc-recovered" || calls.Load() != 2 {
			t.Fatalf("after cooldown: (%q, %v, calls=%d)", tok, err, calls.Load())
		}
	})
}
