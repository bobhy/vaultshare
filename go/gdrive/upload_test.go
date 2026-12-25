package gdrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vaultshare/go/syncstate"
)

// chunkFault is how the fake upload session answers one chunk PUT.
type chunkFault int

const (
	chunkOK           chunkFault = iota // store the bytes, answer as Drive does
	chunk503Stored                      // store the bytes, but answer 503
	chunkDropStored                     // store the bytes, then drop the connection
	chunkLostNoRange                    // Drive lost everything: 308 without Range
	chunkRangePastEnd                   // 308 claiming more bytes than the file has
)

// fakeUploadSession is a Drive resumable-upload session following the
// documented protocol (developers.google.com/workspace/drive/api/guides/
// manage-uploads): chunk PUTs carry "Content-Range: bytes a-b/total", 308 with
// "Range: bytes=0-n" reports what is held (no Range: nothing), a status query
// is an empty PUT with "bytes */total", and the completed upload answers 200
// with the file's metadata. faults[i] applies to the i-th chunk PUT (then
// chunkOK); requests records "chunk@<offset>" and "query" in order.
type fakeUploadSession struct {
	t        *testing.T
	faults   []chunkFault
	mu       sync.Mutex
	got      []byte
	total    int
	chunks   int
	requests []string
}

const uploadedMeta = `{"id":"f-big","name":"big.bin","size":"1024","headRevisionId":"r-2"}`

func (s *fakeUploadSession) handle(w http.ResponseWriter, r *http.Request) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		s.t.Errorf("Authorization header on a session PUT: %q", auth)
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	var from, total int
	cr := r.Header.Get("Content-Range")
	if _, err := fmt.Sscanf(cr, "bytes */%d", &total); err == nil {
		s.requests = append(s.requests, "query")
		s.total = total
		s.replyHeld(w)
		return
	}
	if _, err := fmt.Sscanf(cr, "bytes %d-", &from); err != nil {
		s.t.Errorf("bad Content-Range %q", cr)
		http.Error(w, "bad range", http.StatusBadRequest)
		return
	}
	_, _ = fmt.Sscanf(cr[strings.LastIndexByte(cr, '/')+1:], "%d", &s.total)
	s.requests = append(s.requests, fmt.Sprintf("chunk@%d", from))
	fault := chunkOK
	if s.chunks < len(s.faults) {
		fault = s.faults[s.chunks]
	}
	s.chunks++
	if fault == chunkLostNoRange {
		s.got = nil
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	// Drive keeps bytes it already has; a chunk past what it holds is refused.
	if from <= len(s.got) {
		s.got = append(s.got[:from], body...)
	}
	switch fault {
	case chunk503Stored:
		http.Error(w, "transient", http.StatusServiceUnavailable)
	case chunkDropStored:
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	case chunkRangePastEnd:
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", s.total+100))
		w.WriteHeader(http.StatusPermanentRedirect)
	default:
		s.replyHeld(w)
	}
}

// replyHeld answers with what the session holds: 200 and the metadata when
// complete, else 308 with Range (none when empty).
func (s *fakeUploadSession) replyHeld(w http.ResponseWriter) {
	if s.total > 0 && len(s.got) == s.total {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(uploadedMeta))
		return
	}
	if len(s.got) > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(s.got)-1))
	}
	w.WriteHeader(http.StatusPermanentRedirect)
}

// newUploadFixture starts a fake Drive whose resumable session is session, and
// returns a client with 512-byte chunks and the session's initiating URL. The
// client's backoff sleeps are counted in *sleeps instead of slept.
func newUploadFixture(t *testing.T, session *fakeUploadSession) (client *Client, initURL string, sleeps *int) {
	t.Helper()
	var srvURL string
	client, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.URL.Path == "/upload/drive/v3/files/f-big" && r.Method == http.MethodPatch:
			w.Header().Set("Location", srvURL+"/upload-session/s1")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session/s1" && r.Method == http.MethodPut:
			session.handle(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	srvURL = srv.URL
	client.chunkSize = 512
	sleeps = new(int)
	client.retry.Sleep = func(context.Context, time.Duration) error {
		*sleeps++
		return nil
	}
	return client, srv.URL + "/upload/drive/v3/files/f-big?uploadType=resumable", sleeps
}

// TestResumableUpload: the chunk loop follows Drive's resumable protocol
// through each kind of interruption (remediation B2.2), backing off before
// each retry that follows no progress.
func TestResumableUpload(t *testing.T) {
	cases := []struct {
		name     string
		faults   []chunkFault
		wantErr  string // substring; "" = success with the whole payload on Drive
		requests []string
		sleeps   int // backoffs
	}{
		{"clean", nil, "", []string{"chunk@0", "chunk@512"}, 0},
		{"503 after storing: ask, then resume from Drive's offset", []chunkFault{chunk503Stored}, "",
			[]string{"chunk@0", "query", "chunk@512"}, 1},
		{"308 without Range: Drive holds nothing, start again at 0", []chunkFault{chunkOK, chunkLostNoRange}, "",
			[]string{"chunk@0", "chunk@512", "chunk@0", "chunk@512"}, 1},
		{"connection lost after the last chunk: the status query says complete",
			[]chunkFault{chunkOK, chunkDropStored, chunkDropStored, chunkDropStored}, "",
			[]string{"chunk@0", "chunk@512", "query"}, 1},
		{"Range past the end of the file is an error", []chunkFault{chunkRangePastEnd}, "outside a 1024-byte file", nil, 0},
		{"no progress: backs off, then gives up instead of looping",
			[]chunkFault{chunkLostNoRange, chunkLostNoRange, chunkLostNoRange, chunkLostNoRange, chunkLostNoRange},
			"made no progress", nil, 2},
		{"Drive keeps losing what it acknowledged: gives up",
			[]chunkFault{chunkOK, chunkLostNoRange, chunkOK, chunkLostNoRange, chunkOK, chunkLostNoRange, chunkOK, chunkLostNoRange},
			"lost bytes it had acknowledged", nil, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("A"), 1024)
			session := &fakeUploadSession{t: t, faults: tc.faults}
			client, initURL, sleeps := newUploadFixture(t, session)

			status, body, err := client.uploadResumable(context.Background(), http.MethodPatch,
				initURL, map[string]any{}, "application/octet-stream", payload)
			session.mu.Lock()
			defer session.mu.Unlock()
			if *sleeps != tc.sleeps {
				t.Errorf("%d backoffs, want %d", *sleeps, tc.sleeps)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || status != http.StatusOK || string(body) != uploadedMeta {
				t.Fatalf("uploadResumable = (%d, %s, %v), want 200 with the file's metadata", status, body, err)
			}
			if !bytes.Equal(session.got, payload) {
				t.Fatalf("Drive holds %d bytes, want the 1024-byte payload", len(session.got))
			}
			if fmt.Sprint(session.requests) != fmt.Sprint(tc.requests) {
				t.Fatalf("requests %v, want %v", session.requests, tc.requests)
			}
		})
	}
}

// cancelAfterTransport cancels a context once a response matching last has
// been received in full, standing for a shutdown that lands just as Drive
// answers.
type cancelAfterTransport struct {
	base   http.RoundTripper
	last   func(*http.Request) bool
	cancel context.CancelFunc
}

func (c *cancelAfterTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || !c.last(r) {
		return resp, err
	}
	data, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	c.cancel()
	return resp, readErr
}

// TestResumableUploadCompletedAsContextEnds: a 200 for the final chunk counts
// even if the context is cancelled as it arrives; reporting a failure would
// make the engine upload the same content again.
func TestResumableUploadCompletedAsContextEnds(t *testing.T) {
	session := &fakeUploadSession{t: t}
	client, initURL, _ := newUploadFixture(t, session)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.httpClient = &http.Client{Transport: &cancelAfterTransport{
		base:   client.httpClient.Transport,
		last:   func(r *http.Request) bool { return strings.HasSuffix(r.Header.Get("Content-Range"), "-1023/1024") },
		cancel: cancel,
	}}

	status, body, err := client.uploadResumable(ctx, http.MethodPatch, initURL, map[string]any{},
		"application/octet-stream", bytes.Repeat([]byte("A"), 1024))
	if err != nil || status != http.StatusOK || string(body) != uploadedMeta {
		t.Fatalf("uploadResumable = (%d, %s, %v), want the completed upload", status, body, err)
	}
	if ctx.Err() == nil {
		t.Fatal("setup: the context wasn't cancelled")
	}
}

func TestResumableSessionExpiryAndRestart(t *testing.T) {
	cases := []struct {
		name           string
		expireStatus   int
		expireSessions int // how many sessions return expireStatus on their first chunk PUT
		wantInitCalls  int32
		wantErr        error
	}{
		{"404 restarts session and completes", http.StatusNotFound, 1, 2, nil},
		{"410 restarts session and completes", http.StatusGone, 1, 2, nil},
		{"repeated 410 exhausts restarts", http.StatusGone, resumableSessionRestarts + 1, resumableSessionRestarts, errSessionExpired},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var srvURL string
			var initCalls atomic.Int32
			session := &fakeUploadSession{t: t}

			client, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/google/token/refresh":
					writeTokenRefresh(w)
				case r.URL.Path == "/upload/drive/v3/files/f-big" && r.Method == http.MethodPatch:
					n := initCalls.Add(1)
					w.Header().Set("Location", fmt.Sprintf("%s/upload-session/s%d", srvURL, n))
					w.WriteHeader(http.StatusOK)
				case strings.HasPrefix(r.URL.Path, "/upload-session/s") && r.Method == http.MethodPut:
					if int(initCalls.Load()) <= tc.expireSessions {
						http.Error(w, "session expired", tc.expireStatus)
						return
					}
					session.handle(w, r)
				default:
					http.NotFound(w, r)
				}
			})
			srvURL = srv.URL
			client.chunkSize = 512

			payload := bytes.Repeat([]byte("B"), 1024)
			status, body, err := client.uploadResumable(
				context.Background(),
				http.MethodPatch,
				srv.URL+"/upload/drive/v3/files/f-big?uploadType=resumable",
				map[string]any{},
				"application/octet-stream",
				payload,
			)
			if initCalls.Load() != tc.wantInitCalls {
				t.Errorf("initCalls = %d, want %d", initCalls.Load(), tc.wantInitCalls)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || status != http.StatusOK || string(body) != uploadedMeta {
				t.Fatalf("uploadResumable = (%d, %s, %v), want 200 with metadata", status, body, err)
			}
			session.mu.Lock()
			got := append([]byte(nil), session.got...)
			session.mu.Unlock()
			if !bytes.Equal(got, payload) {
				t.Fatalf("Drive holds %d bytes, want 1024-byte payload", len(got))
			}
		})
	}
}

func TestCreateAndUpdateFileMultipart(t *testing.T) {
	ctx := context.Background()

	t.Run("CreateFile happy path sends multipart/related with generated ID and stamp", func(t *testing.T) {
		var uploadContentType string
		var uploadBody []byte

		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
				writeJSON(w, map[string]any{"files": []any{}})
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/generateIds":
				writeJSON(w, map[string]any{"ids": []string{"gen-42"}})
			case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
				if r.URL.Query().Get("uploadType") != "multipart" {
					t.Errorf("uploadType = %q, want multipart", r.URL.Query().Get("uploadType"))
				}
				uploadContentType = r.Header.Get("Content-Type")
				uploadBody, _ = io.ReadAll(r.Body)
				writeJSON(w, DriveFile{ID: "gen-42", Name: "note.md", Size: "11", HeadRevisionID: "rev-1"})
			default:
				http.NotFound(w, r)
			}
		})

		got, err := client.CreateFile(ctx, "parent-1", "note.md", "", 1700000000000, []byte("hello world"), syncstate.Stamp{Client: "dev-1"})
		if err != nil {
			t.Fatalf("CreateFile: %v", err)
		}
		if got.ID != "gen-42" || got.HeadRevisionID != "rev-1" {
			t.Fatalf("CreateFile = %+v", got)
		}
		if !strings.HasPrefix(uploadContentType, "multipart/related; boundary=") {
			t.Errorf("Content-Type = %q, want multipart/related", uploadContentType)
		}
		bodyStr := string(uploadBody)
		for _, want := range []string{`"id":"gen-42"`, `"name":"note.md"`, `"parent-1"`, `"dev-1"`, "hello world"} {
			if !strings.Contains(bodyStr, want) {
				t.Errorf("multipart body missing %q", want)
			}
		}
	})

	t.Run("CreateFile returns ErrAlreadyExists when child exists without uploading", func(t *testing.T) {
		var genOrUploadCalled atomic.Bool
		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files" {
				writeJSON(w, driveFileListResponse{
					Files: []DriveFile{{ID: "existing-1", Name: "note.md", MimeType: "text/markdown"}},
				})
				return
			}
			genOrUploadCalled.Store(true)
			http.NotFound(w, r)
		})

		_, err := client.CreateFile(ctx, "parent-1", "note.md", "text/markdown", 1700000000000, []byte("hello"), syncstate.Stamp{Client: "dev-1"})
		if !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("CreateFile err = %v, want ErrAlreadyExists", err)
		}
		if genOrUploadCalled.Load() {
			t.Fatal("CreateFile should not call generateIds or upload when file already exists")
		}
	})

	t.Run("UpdateFile happy path sends PATCH multipart/related with stamp", func(t *testing.T) {
		var uploadContentType string
		var uploadBody []byte

		client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch && r.URL.Path == "/upload/drive/v3/files/f-99" {
				if r.URL.Query().Get("uploadType") != "multipart" {
					t.Errorf("uploadType = %q, want multipart", r.URL.Query().Get("uploadType"))
				}
				uploadContentType = r.Header.Get("Content-Type")
				uploadBody, _ = io.ReadAll(r.Body)
				writeJSON(w, DriveFile{ID: "f-99", Name: "note.md", Size: "7", HeadRevisionID: "rev-2"})
				return
			}
			http.NotFound(w, r)
		})

		got, err := client.UpdateFile(ctx, "f-99", "text/markdown", 1700000005000, []byte("updated"), syncstate.Stamp{Client: "dev-2"})
		if err != nil {
			t.Fatalf("UpdateFile: %v", err)
		}
		if got.ID != "f-99" || got.HeadRevisionID != "rev-2" {
			t.Fatalf("UpdateFile = %+v", got)
		}
		if !strings.HasPrefix(uploadContentType, "multipart/related; boundary=") {
			t.Errorf("Content-Type = %q, want multipart/related", uploadContentType)
		}
		bodyStr := string(uploadBody)
		for _, want := range []string{`"dev-2"`, "updated"} {
			if !strings.Contains(bodyStr, want) {
				t.Errorf("multipart body missing %q", want)
			}
		}
	})
}

func TestUploadInputValidation(t *testing.T) {
	ctx := context.Background()
	var httpCalls atomic.Int32
	client, _, _ := newTestClientWithAuth(t, func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	})

	stamp := syncstate.Stamp{Client: "c1"}
	cases := []struct {
		name string
		fn   func() error
	}{
		{"CreateFile empty parentID", func() error { _, err := client.CreateFile(ctx, "", "a.md", "", 0, []byte("hi"), stamp); return err }},
		{"CreateFile whitespace parentID", func() error { _, err := client.CreateFile(ctx, "  ", "a.md", "", 0, []byte("hi"), stamp); return err }},
		{"CreateFile empty name", func() error { _, err := client.CreateFile(ctx, "p-1", "", "", 0, []byte("hi"), stamp); return err }},
		{"CreateFile whitespace name", func() error { _, err := client.CreateFile(ctx, "p-1", " \t ", "", 0, []byte("hi"), stamp); return err }},
		{"UpdateFile empty fileID", func() error { _, err := client.UpdateFile(ctx, "", "", 0, []byte("hi"), stamp); return err }},
		{"UpdateFile whitespace fileID", func() error { _, err := client.UpdateFile(ctx, "  ", "", 0, []byte("hi"), stamp); return err }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); err == nil {
				t.Fatalf("%s: expected validation error, got nil", tc.name)
			}
		})
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("upload validation sent %d HTTP requests, want 0", httpCalls.Load())
	}
}
