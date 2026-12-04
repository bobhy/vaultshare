package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"vaultshare/go/syncstate"
)

// recordedMeta collects the JSON metadata each Drive write request carried: the
// multipart metadata part, the resumable session's initiating body, or a plain
// JSON body.
type recordedMeta struct {
	mu    sync.Mutex
	metas []map[string]any
}

func (r *recordedMeta) add(t *testing.T, raw []byte) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Errorf("request metadata is not JSON: %v: %q", err, raw)
		return
	}
	r.mu.Lock()
	r.metas = append(r.metas, m)
	r.mu.Unlock()
}

func (r *recordedMeta) last(t *testing.T) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.metas) == 0 {
		t.Fatal("no write request was recorded")
	}
	return r.metas[len(r.metas)-1]
}

// multipartMeta returns the first (metadata) part of a multipart/related body.
// Called inside an HTTP handler goroutine, so it reports errors via t.Errorf
// rather than t.Fatalf.
func multipartMeta(t *testing.T, r *http.Request) []byte {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		t.Errorf("Content-Type: %v", err)
		return nil
	}
	if mediaType != "multipart/related" {
		t.Errorf("Content-Type media type = %q, want multipart/related", mediaType)
		return nil
	}
	part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
	if err != nil {
		t.Errorf("metadata part: %v", err)
		return nil
	}
	b, err := io.ReadAll(part)
	if err != nil {
		t.Errorf("read metadata part: %v", err)
		return nil
	}
	return b
}

// stampServer is a fake Drive that accepts creates, updates (multipart and
// resumable), trash and untrash, recording each request's metadata.
func stampServer(t *testing.T, rec *recordedMeta, requests *atomic.Int32) *Client {
	t.Helper()
	var srvURL string
	okFile := `{"id":"f-1","name":"a.md","headRevisionId":"r-2"}`
	client, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/google/token/refresh" {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.URL.Path == "/drive/v3/files" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"files":[]}`))
		case r.URL.Path == "/drive/v3/files/generateIds":
			_, _ = w.Write([]byte(`{"ids":["f-1"]}`))
		case strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files") && q.Get("uploadType") == "multipart":
			rec.add(t, multipartMeta(t, r))
			_, _ = w.Write([]byte(okFile))
		case strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files") && q.Get("uploadType") == "resumable":
			b, _ := io.ReadAll(r.Body)
			rec.add(t, b)
			w.Header().Set("Location", srvURL+"/upload-session/s1")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session/s1":
			_, _ = io.Copy(io.Discard, r.Body)
			var from, to, total int
			if _, err := parseContentRange(r.Header.Get("Content-Range"), &from, &to, &total); err != nil || to+1 < total {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(to))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			_, _ = w.Write([]byte(okFile))
		case r.URL.Path == "/drive/v3/files/f-1" && r.Method == http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			rec.add(t, b)
			_, _ = w.Write([]byte(`{"id":"f-1","trashed":false}`))
		default:
			http.NotFound(w, r)
		}
	})
	srvURL = srv.URL
	return client
}

// parseContentRange parses a Content-Range header of the form "bytes A-B/T".
func parseContentRange(header string, from, to, total *int) (int, error) {
	rest, ok := strings.CutPrefix(header, "bytes ")
	if !ok {
		return 0, errors.New("no bytes prefix")
	}
	span, tot, ok := strings.Cut(rest, "/")
	a, b, ok2 := strings.Cut(span, "-")
	if !ok || !ok2 {
		return 0, errors.New("bad range")
	}
	var err error
	if *from, err = strconv.Atoi(a); err != nil {
		return 0, err
	}
	if *to, err = strconv.Atoi(b); err != nil {
		return 0, err
	}
	if *total, err = strconv.Atoi(tot); err != nil {
		return 0, err
	}
	return 3, nil
}

// TestStampsSentInTheSameRequest covers drive-api-design.md §7: every write,
// trash and untrash carries exactly the appProperties of the §5 table, in the
// same request as the content or the trashed flag.
func TestStampsSentInTheSameRequest(t *testing.T) {
	ctx := context.Background()
	stamp := syncstate.Stamp{Client: "client-a", Base: "r-1"}
	writeProps := map[string]any{"vsw": "client-a", "vsb": "r-1", "vst": nil, "vstb": nil}
	big := bytes.Repeat([]byte("x"), multipartUploadLimit+1)

	cases := []struct {
		name      string
		call      func(c *Client) error
		wantProps map[string]any
		// wantTrashed is the trashed value the same request must carry, if any.
		wantTrashed any
	}{
		{
			name: "create carries the write stamp",
			call: func(c *Client) error {
				_, err := c.CreateFile(ctx, "p-1", "a.md", "text/markdown", 1, []byte("hi"), syncstate.Stamp{Client: "client-a"})
				return err
			},
			wantProps: map[string]any{"vsw": "client-a", "vsb": nil, "vst": nil, "vstb": nil},
		},
		{
			name: "multipart update carries the write stamp and clears the trash stamp",
			call: func(c *Client) error {
				_, err := c.UpdateFile(ctx, "f-1", "text/markdown", 1, []byte("hi"), stamp)
				return err
			},
			wantProps: writeProps,
		},
		{
			name: "resumable update carries the stamp in the initiating request",
			call: func(c *Client) error {
				_, err := c.UpdateFile(ctx, "f-1", "application/octet-stream", 1, big, stamp)
				return err
			},
			wantProps: writeProps,
		},
		{
			name: "trash carries the trash stamp only",
			call: func(c *Client) error {
				return c.TrashFile(ctx, "f-1", syncstate.Stamp{Client: "client-a", Base: "r-7"})
			},
			wantProps:   map[string]any{"vst": "client-a", "vstb": "r-7"},
			wantTrashed: true,
		},
		{
			name: "untrash clears the trash stamp",
			call: func(c *Client) error {
				_, err := c.UntrashFile(ctx, "f-1")
				return err
			},
			wantProps:   map[string]any{"vst": nil, "vstb": nil},
			wantTrashed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordedMeta{}
			var requests atomic.Int32
			client := stampServer(t, rec, &requests)
			if err := tc.call(client); err != nil {
				t.Fatalf("call: %v", err)
			}
			meta := rec.last(t)
			if got := meta["appProperties"]; !reflect.DeepEqual(got, tc.wantProps) {
				t.Errorf("appProperties = %#v, want %#v", got, tc.wantProps)
			}
			if tc.wantTrashed != nil && meta["trashed"] != tc.wantTrashed {
				t.Errorf("trashed = %v in the same request, want %v", meta["trashed"], tc.wantTrashed)
			}
		})
	}
}

// TestInvalidStampRejectedBeforeAnyRequest checks that a stamp Drive would
// reject, or one with no client, fails before anything is sent.
func TestInvalidStampRejectedBeforeAnyRequest(t *testing.T) {
	ctx := context.Background()
	tooLong := strings.Repeat("x", maxAppPropertyBytes)
	cases := []struct {
		name string
		call func(c *Client) error
	}{
		{"create, client too long", func(c *Client) error {
			_, err := c.CreateFile(ctx, "p-1", "a.md", "", 1, []byte("hi"), syncstate.Stamp{Client: tooLong})
			return err
		}},
		{"update, base too long", func(c *Client) error {
			_, err := c.UpdateFile(ctx, "f-1", "", 1, []byte("hi"), syncstate.Stamp{Client: "c", Base: tooLong})
			return err
		}},
		{"trash, no client", func(c *Client) error {
			return c.TrashFile(ctx, "f-1", syncstate.Stamp{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			client := stampServer(t, &recordedMeta{}, &requests)
			if err := tc.call(client); !errors.Is(err, ErrInvalidStamp) {
				t.Fatalf("err = %v, want ErrInvalidStamp", err)
			}
			if n := requests.Load(); n != 0 {
				t.Fatalf("%d Drive requests were sent for an invalid stamp", n)
			}
		})
	}
}

// TestStampsAndExplicitlyTrashedParsedFromEveryListing checks that files.get,
// files.list and changes.list all yield the stamps and explicitlyTrashed.
func TestStampsAndExplicitlyTrashedParsedFromEveryListing(t *testing.T) {
	ctx := context.Background()
	file := `{"id":"f-1","name":"a.md","parents":["p-1"],"trashed":true,"explicitlyTrashed":true,` +
		`"appProperties":{"vsw":"client-a","vsb":"r-1","vst":"client-b","vstb":"r-2","other":"ignored"}}`
	plain := `{"id":"f-2","name":"b.md","parents":["p-1"]}`
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/google/token/refresh":
			writeTokenRefresh(w)
		case r.URL.Path == "/drive/v3/files/f-1":
			if !strings.Contains(r.URL.Query().Get("fields"), "appProperties") {
				t.Errorf("files.get fields lack appProperties: %q", r.URL.Query().Get("fields"))
			}
			_, _ = w.Write([]byte(file))
		case r.URL.Path == "/drive/v3/files":
			_, _ = w.Write([]byte(`{"files":[` + file + `,` + plain + `]}`))
		case r.URL.Path == "/drive/v3/changes":
			_, _ = w.Write([]byte(`{"newStartPageToken":"t2","changes":[{"fileId":"f-1","file":` + file + `}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	wantWrite := &syncstate.Stamp{Client: "client-a", Base: "r-1"}
	wantTrash := &syncstate.Stamp{Client: "client-b", Base: "r-2"}
	check := func(source string, f DriveFile) {
		t.Helper()
		if !reflect.DeepEqual(f.Write, wantWrite) || !reflect.DeepEqual(f.Trash, wantTrash) || !f.ExplicitlyTrashed {
			t.Errorf("%s: Write=%+v Trash=%+v ExplicitlyTrashed=%v", source, f.Write, f.Trash, f.ExplicitlyTrashed)
		}
	}

	got, _, err := client.GetFileMeta(ctx, "f-1")
	if err != nil {
		t.Fatal(err)
	}
	check("files.get", got)

	_, files, err := client.ListChildren(ctx, "p-1")
	if err != nil || len(files) != 2 {
		t.Fatalf("ListChildren = %d files, %v", len(files), err)
	}
	check("files.list", files[0])
	if files[1].Write != nil || files[1].Trash != nil {
		t.Errorf("file without appProperties got stamps: %+v", files[1])
	}

	page, err := client.ListChanges(ctx, "t1")
	if err != nil || len(page.Changes) != 1 {
		t.Fatalf("ListChanges = %+v, %v", page, err)
	}
	check("changes.list", *page.Changes[0].File)
}

// TestDownloadRevisionRestrictedIsNotFound covers the guard for Google's
// documented (but, per live test V1, unenforced) Keep Forever restriction.
func TestDownloadRevisionRestrictedIsNotFound(t *testing.T) {
	ctx := context.Background()
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/google/token/refresh":
			writeTokenRefresh(w)
		case "/drive/v3/files/f-1/revisions/restricted":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"errors":[{"reason":"downloadRestrictedForRevision"}]}}`))
		case "/drive/v3/files/f-1/revisions/denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"errors":[{"reason":"insufficientFilePermissions"}]}}`))
		default:
			http.NotFound(w, r)
		}
	})
	data, found, err := client.DownloadRevision(ctx, "f-1", "restricted")
	if err != nil || found || data != nil {
		t.Fatalf("restricted revision = (%v, %v, %v), want not found", data, found, err)
	}
	if _, _, err := client.DownloadRevision(ctx, "f-1", "denied"); err == nil {
		t.Fatal("another 403 must stay an error")
	}
}

func TestPickCanonicalFolderSmallestID(t *testing.T) {
	folders := []DriveFile{
		{ID: "b-2", ModifiedTime: "2020-01-01T00:00:00Z"},
		{ID: "a-9", ModifiedTime: "2030-01-01T00:00:00Z"},
		{ID: "c-1", ModifiedTime: "2010-01-01T00:00:00Z"},
	}
	if got := pickCanonicalFolder(folders); got.ID != "a-9" {
		t.Fatalf("pickCanonicalFolder = %s, want a-9 (smallest ID, whatever the times)", got.ID)
	}
}
