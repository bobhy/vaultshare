package gdrive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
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

// TestResumableUpload: the chunk loop follows Drive's resumable protocol
// through each kind of interruption (remediation B2.2).
func TestResumableUpload(t *testing.T) {
	cases := []struct {
		name     string
		faults   []chunkFault
		wantErr  string // substring; "" = success with the whole payload on Drive
		requests []string
	}{
		{"clean", nil, "", []string{"chunk@0", "chunk@512"}},
		{"503 after storing: ask, then resume from Drive's offset", []chunkFault{chunk503Stored}, "",
			[]string{"chunk@0", "query", "chunk@512"}},
		{"308 without Range: Drive holds nothing, start again at 0", []chunkFault{chunkOK, chunkLostNoRange}, "",
			[]string{"chunk@0", "chunk@512", "chunk@0", "chunk@512"}},
		{"connection lost after the last chunk: the status query says complete",
			[]chunkFault{chunkOK, chunkDropStored, chunkDropStored, chunkDropStored}, "",
			[]string{"chunk@0", "chunk@512", "query"}},
		{"Range past the end of the file is an error", []chunkFault{chunkRangePastEnd}, "outside a 1024-byte file", nil},
		{"no progress: gives up instead of looping",
			[]chunkFault{chunkLostNoRange, chunkLostNoRange, chunkLostNoRange, chunkLostNoRange, chunkLostNoRange},
			"made no progress", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("A"), 1024)
			session := &fakeUploadSession{t: t, faults: tc.faults}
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

			status, body, err := client.uploadResumable(context.Background(), http.MethodPatch,
				srv.URL+"/upload/drive/v3/files/f-big?uploadType=resumable", map[string]any{}, "application/octet-stream", payload)
			session.mu.Lock()
			defer session.mu.Unlock()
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
