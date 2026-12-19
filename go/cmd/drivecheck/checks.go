//go:build livedrive

package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	textMime = "text/markdown"
	binMime  = "application/octet-stream"
	// Stamp keys as specified in dev-docs/drive-api-design.md.
	keyWriter      = "vsw"
	keyBase        = "vsb"
	keyTrasher     = "vst"
	keyTrashedBase = "vstb"

	feedTimeout  = 3 * time.Minute
	feedInterval = time.Second
	// resumableChunk is Drive's required granularity for non-final chunks.
	resumableChunk = 256 * 1024
)

func md5hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func content(label string, i int) []byte {
	return fmt.Appendf(nil, "# %s\n\nrevision %d written at %s\n", label, i, time.Now().UTC().Format(time.RFC3339Nano))
}

// waitFeed polls the change feed from token until match accepts an entry or
// feedTimeout passes. It returns the matching entry, the token to continue from
// and how long the wait took.
func waitFeed(ctx context.Context, a *api, token string, match func(change) bool) (*change, string, time.Duration, error) {
	return waitFeedTimeout(ctx, a, token, feedTimeout, match)
}

// waitFeedTimeout polls the change feed from token until match accepts an entry
// or timeout passes.
func waitFeedTimeout(ctx context.Context, a *api, token string, timeout time.Duration, match func(change) bool) (*change, string, time.Duration, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		entries, next, err := a.listChanges(ctx, token)
		if err != nil {
			return nil, token, 0, err
		}
		token = next
		for i := range entries {
			if match(entries[i]) {
				return &entries[i], token, time.Since(start), nil
			}
		}
		if time.Now().After(deadline) {
			return nil, token, time.Since(start), nil
		}
		select {
		case <-ctx.Done():
			return nil, token, 0, ctx.Err()
		case <-time.After(feedInterval):
		}
	}
}

// checkV1 writes three revisions and tries to download the middle one, which is
// neither the head nor marked Keep Forever. A second file uploaded with
// keepRevisionForever=true is the control.
func checkV1(ctx context.Context, e *env, r *result) error {
	try := func(label string, keep bool) (ok bool, err error) {
		q := func() url.Values {
			if keep {
				return url.Values{"keepRevisionForever": {"true"}}
			}
			return nil
		}
		v0 := content(label, 0)
		f, err := e.a.createFile(ctx, e.root, label+".md", textMime, v0)
		if err != nil {
			return false, err
		}
		if keep {
			// Creation has no keepRevisionForever; mark the first revision with an update.
			if f, err = e.a.updateContent(ctx, f.ID, textMime, v0, nil, q()); err != nil {
				return false, err
			}
		}
		v1 := content(label, 1)
		if f, err = e.a.updateContent(ctx, f.ID, textMime, v1, nil, q()); err != nil {
			return false, err
		}
		mid := f.Head
		if f, err = e.a.updateContent(ctx, f.ID, textMime, content(label, 2), nil, q()); err != nil {
			return false, err
		}
		if f.Head == mid {
			r.note("%s: the third upload did not create a new head revision (%s); cannot test", label, mid)
			return false, nil
		}
		revs, err := e.a.listRevisions(ctx, f.ID)
		if err != nil {
			return false, err
		}
		var kept []string
		for _, rv := range revs {
			if rv.KeepForever {
				kept = append(kept, rv.ID)
			}
		}
		r.note("%s: %d revisions listed, keepForever on %d; middle revision %s, head %s", label, len(revs), len(kept), mid, f.Head)
		status, body, err := e.a.downloadRevision(ctx, f.ID, mid)
		if err != nil {
			return false, err
		}
		if status != http.StatusOK {
			r.note("%s: downloading the middle revision returned %d: %s", label, status, strings.Join(strings.Fields(string(body)), " "))
			return false, nil
		}
		match := md5hex(body) == md5hex(v1)
		r.note("%s: middle revision downloaded (%d bytes), content matches what was uploaded: %v", label, len(body), match)
		return match, nil
	}

	plain, err := try("v1-plain", false)
	if err != nil {
		return err
	}
	kept, err := try("v1-keep-forever", true)
	if err != nil {
		return err
	}
	if !kept {
		r.note("the Keep Forever control also failed, so the test itself may be wrong")
		r.verdict = verdictInconclusive
		return nil
	}
	r.decide(plain)
	if !plain {
		r.note("consequence (plan P0.3): text uploads need keepRevisionForever=true and cleanup of old kept revisions")
	}
	r.note("not covered: download after the 30-day or 100-revision pruning")
	return nil
}

// checkV2 writes content plus a stamp in one request while a second goroutine
// reads the file as fast as it can, looking for a state where the new content is
// visible without its stamp (or the reverse). Then it does the same for trash plus
// a trash stamp, and checks that the feed reports each as one consistent entry.
func checkV2(ctx context.Context, e *env, r *result) error {
	f, err := e.a.createFile(ctx, e.root, "v2-stamp.md", textMime, content("v2", 0))
	if err != nil {
		return err
	}
	token, err := e.a.startPageToken(ctx)
	if err != nil {
		return err
	}

	// stampFor maps each written content MD5 to the writer stamp sent with it.
	var mu sync.Mutex
	stampFor := map[string]string{f.MD5: ""}
	torn := 0
	reads := 0
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := e.a.getFile(ctx, f.ID)
			if err != nil {
				continue
			}
			mu.Lock()
			reads++
			if want, known := stampFor[got.MD5]; known && got.AppProperties[keyWriter] != want {
				torn++
			}
			mu.Unlock()
		}
	})

	const writes = 8
	head := f.Head
	var lastStamp string
	for i := 1; i <= writes; i++ {
		data := content("v2", i)
		lastStamp = fmt.Sprintf("client-%d", i)
		mu.Lock()
		stampFor[md5hex(data)] = lastStamp
		mu.Unlock()
		meta := map[string]any{"appProperties": map[string]any{keyWriter: lastStamp, keyBase: head}}
		got, err := e.a.updateContent(ctx, f.ID, textMime, data, meta, nil)
		if err != nil {
			close(stop)
			wg.Wait()
			return err
		}
		if got.AppProperties[keyWriter] != lastStamp || got.AppProperties[keyBase] != head || got.MD5 != md5hex(data) {
			r.note("write %d: the response did not carry both the new content and its stamp (%v)", i, got.AppProperties)
			r.decide(false)
		}
		head = got.Head
	}
	close(stop)
	wg.Wait()
	r.note("content + stamp: %d writes, %d concurrent reads, %d reads saw content without its own stamp", writes, reads, torn)
	r.decide(torn == 0)

	c, token, wait, err := waitFeed(ctx, e.a, token, func(c change) bool {
		return c.FileID == f.ID && c.File != nil && c.File.Head == head
	})
	if err != nil {
		return err
	}
	if c == nil {
		r.note("the feed did not show the final write within %s", feedTimeout)
		r.verdict = verdictInconclusive
		return nil
	}
	r.note("feed showed the final write after %s, stamp %q (expected %q)", wait.Round(time.Millisecond), c.File.AppProperties[keyWriter], lastStamp)
	r.decide(c.File.AppProperties[keyWriter] == lastStamp)

	// Trash plus trash stamp in one metadata request.
	trashStamp := map[string]any{keyTrasher: "client-trash", keyTrashedBase: head}
	got, err := e.a.patchMeta(ctx, f.ID, map[string]any{"trashed": true, "appProperties": trashStamp}, nil)
	if err != nil {
		return err
	}
	okResp := got.Trashed && got.AppProperties[keyTrasher] == "client-trash" && got.AppProperties[keyTrashedBase] == head
	r.note("trash + stamp: response trashed=%v, %s=%q, %s=%q", got.Trashed, keyTrasher, got.AppProperties[keyTrasher],
		keyTrashedBase, got.AppProperties[keyTrashedBase])
	r.decide(okResp)
	c, _, wait, err = waitFeed(ctx, e.a, token, func(c change) bool {
		return c.FileID == f.ID && (c.Removed || (c.File != nil && c.File.Trashed))
	})
	if err != nil {
		return err
	}
	if c == nil || c.File == nil {
		r.note("the feed did not show the trash as a file entry within %s", feedTimeout)
		r.verdict = verdictInconclusive
		return nil
	}
	r.note("feed showed the trash after %s with %s=%q", wait.Round(time.Millisecond), keyTrasher, c.File.AppProperties[keyTrasher])
	r.decide(c.File.AppProperties[keyTrasher] == "client-trash")

	// Untrash clearing the trash stamp in the same request (design: untrash clears it).
	got, err = e.a.patchMeta(ctx, f.ID, map[string]any{
		"trashed":       false,
		"appProperties": map[string]any{keyTrasher: nil, keyTrashedBase: nil},
	}, nil)
	if err != nil {
		return err
	}
	_, hasT := got.AppProperties[keyTrasher]
	r.note("untrash + clear: trashed=%v, trash stamp still present=%v, writer stamp kept=%v",
		got.Trashed, hasT, got.AppProperties[keyWriter] == lastStamp)
	r.decide(!got.Trashed && !hasT && got.AppProperties[keyWriter] == lastStamp)
	return nil
}

// checkV3 applies each metadata-only edit the engine makes and checks that the
// head revision does not move.
func checkV3(ctx context.Context, e *env, r *result) error {
	f, err := e.a.createFile(ctx, e.root, "v3-meta.md", textMime, content("v3", 0))
	if err != nil {
		return err
	}
	sub, err := e.a.createFolder(ctx, e.root, "v3-sub")
	if err != nil {
		return err
	}
	head, ver := f.Head, f.Version
	steps := []struct {
		name string
		meta map[string]any
		q    url.Values
	}{
		{"write appProperties", map[string]any{"appProperties": map[string]any{keyWriter: "client-a"}}, nil},
		{"rename", map[string]any{"name": "v3-renamed.md"}, nil},
		{"move", map[string]any{}, url.Values{"addParents": {sub.ID}, "removeParents": {e.root}}},
		{"trash", map[string]any{"trashed": true}, nil},
		{"untrash", map[string]any{"trashed": false}, nil},
		{"clear appProperties", map[string]any{"appProperties": map[string]any{keyWriter: nil}}, nil},
	}
	all := true
	for _, s := range steps {
		got, err := e.a.patchMeta(ctx, f.ID, s.meta, s.q)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		same := got.Head == head
		all = all && same
		r.note("%s: headRevisionId unchanged=%v (version %s → %s)", s.name, same, ver, got.Version)
		ver = got.Version
	}
	revs, err := e.a.listRevisions(ctx, f.ID)
	if err != nil {
		return err
	}
	r.note("revisions listed after all edits: %d (expected 1)", len(revs))
	r.decide(all && len(revs) == 1)
	return nil
}

// checkV4 has two writers create and update files concurrently while a poller
// follows the feed the way an idle client would. Every write must show up, and
// the delay from write to feed entry is reported.
func checkV4(ctx context.Context, e *env, r *result) error {
	token, err := e.a.startPageToken(ctx)
	if err != nil {
		return err
	}
	const perWriter = 6

	type written struct {
		at   time.Time
		head string
	}
	var mu sync.Mutex
	want := map[string]written{} // file ID → its last write
	var lags []time.Duration
	seenHead := map[string]bool{} // fileID+head seen in the feed

	stop := make(chan struct{})
	var poll sync.WaitGroup
	var pollErr error
	poll.Go(func() {
		tok := token
		for {
			entries, next, err := e.a.listChanges(ctx, tok)
			if err != nil {
				pollErr = err
				return
			}
			tok = next
			now := time.Now()
			mu.Lock()
			for _, c := range entries {
				if c.File == nil {
					continue
				}
				k := c.FileID + "/" + c.File.Head
				if w, ok := want[c.FileID]; ok && w.head == c.File.Head && !seenHead[k] {
					lags = append(lags, now.Sub(w.at))
				}
				seenHead[k] = true
			}
			done := len(want) == 2*perWriter
			for id, w := range want {
				done = done && seenHead[id+"/"+w.head]
			}
			mu.Unlock()
			select {
			case <-stop:
				if done {
					return
				}
			default:
			}
			select {
			case <-ctx.Done():
				pollErr = ctx.Err()
				return
			case <-time.After(feedInterval):
			}
		}
	})

	writer := func(name string) error {
		for i := range perWriter {
			f, err := e.a.createFile(ctx, e.root, fmt.Sprintf("v4-%s-%d.md", name, i), textMime, content(name, 0))
			if err != nil {
				return err
			}
			mu.Lock()
			want[f.ID] = written{at: time.Now(), head: f.Head}
			mu.Unlock()
			f, err = e.a.updateContent(ctx, f.ID, textMime, content(name, 1), nil, nil)
			if err != nil {
				return err
			}
			mu.Lock()
			want[f.ID] = written{at: time.Now(), head: f.Head}
			mu.Unlock()
		}
		return nil
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() { errs[0] = writer("a") })
	wg.Go(func() { errs[1] = writer("b") })
	wg.Wait()
	finished := time.Now()
	close(stop)

	// Bound the poller: it exits when everything is seen; give up after feedTimeout.
	waited := make(chan struct{})
	go func() { poll.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(feedTimeout):
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if pollErr != nil {
		return pollErr
	}

	mu.Lock()
	defer mu.Unlock()
	missing := 0
	for id, w := range want {
		if !seenHead[id+"/"+w.head] {
			missing++
		}
	}
	r.note("%d files, each created and then updated by one of two concurrent writers; final state missing from the feed for %d (waited %s after the last write)",
		len(want), missing, time.Since(finished).Round(time.Second))
	if len(lags) > 0 {
		lo, hi, sum := lags[0], lags[0], time.Duration(0)
		for _, l := range lags {
			lo, hi, sum = min(lo, l), max(hi, l), sum+l
		}
		r.note("delay from write to feed entry over %d entries: min %s, mean %s, max %s (poll interval %s)",
			len(lags), lo.Round(time.Millisecond), (sum / time.Duration(len(lags))).Round(time.Millisecond),
			hi.Round(time.Millisecond), feedInterval)
	}
	r.decide(missing == 0)
	r.note("one run; a pass shows no skip was seen here, not that none can happen")
	return nil
}

// failingReader yields n bytes from data and then fails, like a dropped connection.
type failingReader struct {
	r io.Reader
	n int
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("simulated connection drop")
	}
	p = p[:min(len(p), f.n)]
	n, err := f.r.Read(p)
	f.n -= n
	return n, err
}

// checkV5 starts resumable updates and abandons them at two points: after one
// complete chunk, and in the middle of a chunk (a dropped connection). The head
// and content must stay as they were.
func checkV5(ctx context.Context, e *env, r *result) error {
	orig := content("v5", 0)
	f, err := e.a.createFile(ctx, e.root, "v5-resumable.bin", binMime, orig)
	if err != nil {
		return err
	}
	data := bytes.Repeat([]byte("vaultshare drivecheck v5 "), (3*resumableChunk)/25+1)[:3*resumableChunk]

	verify := func(when string) (bool, error) {
		got, err := e.a.getFile(ctx, f.ID)
		if err != nil {
			return false, err
		}
		same := got.Head == f.Head && got.MD5 == f.MD5
		r.note("%s: head unchanged=%v, content unchanged=%v", when, got.Head == f.Head, got.MD5 == f.MD5)
		return same, nil
	}

	// Abandoned after one whole chunk.
	session, err := e.a.startResumableUpdate(ctx, f.ID, binMime, len(data))
	if err != nil {
		return err
	}
	status, hdr, _, err := e.a.putRange(ctx, session, bytes.NewReader(data[:resumableChunk]), 0, resumableChunk, len(data))
	if err != nil {
		return err
	}
	r.note("after one of three chunks the session answered %d, Range %q", status, hdr.Get("Range"))
	ok1, err := verify("abandoned after one chunk")
	if err != nil {
		return err
	}

	// Connection dropped half-way through a chunk.
	session, err = e.a.startResumableUpdate(ctx, f.ID, binMime, len(data))
	if err != nil {
		return err
	}
	_, _, _, dropErr := e.a.putRange(ctx, session,
		&failingReader{r: bytes.NewReader(data[:resumableChunk]), n: resumableChunk / 2}, 0, resumableChunk, len(data))
	r.note("mid-chunk drop: client saw %v", dropErr)
	status, hdr, _, err = e.a.putRange(ctx, session, http.NoBody, 0, 0, len(data))
	if err == nil {
		r.note("session status query after the drop: %d, Range %q", status, hdr.Get("Range"))
	}
	ok2, err := verify("dropped mid-chunk")
	if err != nil {
		return err
	}

	time.Sleep(5 * time.Second)
	ok3, err := verify("5 s later")
	if err != nil {
		return err
	}
	r.decide(ok1 && ok2 && ok3)
	r.note("not covered: a session left open for days (Google expires sessions after about a week)")
	return nil
}

// checkV6 trashes a file directly, trashes a folder holding a file, and deletes a
// file permanently, and reports how each appears in the feed.
func checkV6(ctx context.Context, e *env, r *result) error {
	direct, err := e.a.createFile(ctx, e.root, "v6-direct.md", textMime, content("v6", 0))
	if err != nil {
		return err
	}
	folder, err := e.a.createFolder(ctx, e.root, "v6-folder")
	if err != nil {
		return err
	}
	inner, err := e.a.createFile(ctx, folder.ID, "v6-inner.md", textMime, content("v6", 1))
	if err != nil {
		return err
	}
	gone, err := e.a.createFile(ctx, e.root, "v6-deleted.md", textMime, content("v6", 2))
	if err != nil {
		return err
	}
	token, err := e.a.startPageToken(ctx)
	if err != nil {
		return err
	}
	if _, err := e.a.patchMeta(ctx, direct.ID, map[string]any{"trashed": true}, nil); err != nil {
		return err
	}
	if _, err := e.a.patchMeta(ctx, folder.ID, map[string]any{"trashed": true}, nil); err != nil {
		return err
	}
	if err := e.a.deleteFile(ctx, gone.ID); err != nil {
		return err
	}

	report := func(label, id string) (*change, error) {
		var c *change
		var wait time.Duration
		var err error
		c, token, wait, err = waitFeed(ctx, e.a, token, func(c change) bool {
			return c.FileID == id && (c.Removed || (c.File != nil && c.File.Trashed))
		})
		if err != nil {
			return nil, err
		}
		switch {
		case c == nil:
			r.note("%s: no feed entry within %s", label, feedTimeout)
		case c.Removed:
			r.note("%s: removed=true after %s", label, wait.Round(time.Millisecond))
		default:
			r.note("%s: removed=false, trashed=%v, explicitlyTrashed=%v after %s", label, c.File.Trashed,
				c.File.ExplicitlyTrashed, wait.Round(time.Millisecond))
		}
		return c, nil
	}
	// The feed is re-read from the same token for each target (waitFeed advances
	// it), so save the starting point.
	start := token
	cd, err := report("directly trashed file", direct.ID)
	if err != nil {
		return err
	}
	token = start
	ci, err := report("file inside a trashed folder", inner.ID)
	if err != nil {
		return err
	}
	token = start
	cg, err := report("permanently deleted file (information only)", gone.ID)
	if err != nil {
		return err
	}
	if cd == nil {
		r.verdict = verdictInconclusive
		return nil
	}
	r.decide(!cd.Removed && cd.File.Trashed && cd.File.ExplicitlyTrashed)
	if ci != nil {
		// The design (C11) relies on explicitlyTrashed=false here.
		r.decide(!ci.Removed && ci.File.Trashed && !ci.File.ExplicitlyTrashed)
	} else {
		r.note("design C11 assumes an entry for files inside a trashed folder; none was seen")
	}
	_ = cg
	return nil
}

// checkV7 verifies Mechanism A constraints on folder appProperties:
// changes.list delivery and latency, modifiedTime/version side effects,
// sequential and concurrent per-key PATCH merge, selective null deletion,
// no-op PATCH feed behavior, 124 UTF-8 byte limit, 30-key cap, and atomic
// prune-and-insert at the 30-key cap.
func checkV7(ctx context.Context, e *env, r *result) error {
	// Sub-check 1: Folder appProperties PATCH + changes.list delivery + modifiedTime/version.
	folder, err := e.a.createFolder(ctx, e.root, "v7-presence")
	if err != nil {
		return err
	}
	origMod := folder.ModifiedTime
	origVer := folder.Version

	token, err := e.a.startPageToken(ctx)
	if err != nil {
		return err
	}
	f1, err := e.a.patchMeta(ctx, folder.ID, map[string]any{
		"appProperties": map[string]any{"vsp_c1": "v:1700000001"},
	}, nil)
	if err != nil {
		return err
	}
	modNote := "unchanged"
	if f1.ModifiedTime != origMod {
		modNote = fmt.Sprintf("changed (%s -> %s)", origMod, f1.ModifiedTime)
	}
	verNote := "unchanged"
	if f1.Version != origVer {
		verNote = fmt.Sprintf("changed (%s -> %s)", origVer, f1.Version)
	}
	r.note("1. initial PATCH metadata: modifiedTime %s, version %s", modNote, verNote)

	c1, token, wait1, err := waitFeedTimeout(ctx, e.a, token, 30*time.Second, func(c change) bool {
		return c.FileID == folder.ID && c.File != nil && c.File.AppProperties["vsp_c1"] == "v:1700000001"
	})
	if err != nil {
		return err
	}
	if c1 == nil {
		r.note("1. initial PATCH feed entry: not seen within 30s")
	} else {
		r.note("1. initial PATCH feed entry: arrived in %s (removed=%v, trashed=%v)",
			wait1.Round(time.Millisecond), c1.Removed, c1.File.Trashed)
	}
	r.decide(f1.AppProperties["vsp_c1"] == "v:1700000001" && c1 != nil && !c1.Removed && !c1.File.Trashed)

	// Sub-check 2: Sequential per-key PATCH merge + feed.
	f2, err := e.a.patchMeta(ctx, folder.ID, map[string]any{
		"appProperties": map[string]any{"vsp_c2": "e:1700000002"},
	}, nil)
	if err != nil {
		return err
	}
	c2, token, wait2, err := waitFeedTimeout(ctx, e.a, token, 30*time.Second, func(c change) bool {
		return c.FileID == folder.ID && c.File != nil &&
			c.File.AppProperties["vsp_c1"] == "v:1700000001" &&
			c.File.AppProperties["vsp_c2"] == "e:1700000002"
	})
	if err != nil {
		return err
	}
	if c2 == nil {
		r.note("2. sequential merge feed entry: not seen within 30s (response c1=%q, c2=%q)",
			f2.AppProperties["vsp_c1"], f2.AppProperties["vsp_c2"])
	} else {
		r.note("2. sequential merge: c1 and c2 merged, feed arrived in %s", wait2.Round(time.Millisecond))
	}
	r.decide(f2.AppProperties["vsp_c1"] == "v:1700000001" &&
		f2.AppProperties["vsp_c2"] == "e:1700000002" &&
		c2 != nil)

	// Sub-check 3: Concurrent multi-client PATCHes on 6 distinct keys.
	const peerCount = 6
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, peerCount)
	for i := range peerCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			key := fmt.Sprintf("vsp_p%d", idx)
			val := fmt.Sprintf("v:%d", 1700000010+idx)
			_, errs[idx] = e.a.patchMeta(ctx, folder.ID, map[string]any{
				"appProperties": map[string]any{key: val},
			}, nil)
		}(i)
	}
	close(startCh)
	wg.Wait()

	errCount := 0
	for i, perr := range errs {
		if perr != nil {
			errCount++
			r.note("3. concurrent PATCH peer %d failed: %v", i, perr)
		}
	}
	f3, err := e.a.getFile(ctx, folder.ID)
	if err != nil {
		return err
	}
	expected := map[string]string{
		"vsp_c1": "v:1700000001",
		"vsp_c2": "e:1700000002",
	}
	for i := range peerCount {
		expected[fmt.Sprintf("vsp_p%d", i)] = fmt.Sprintf("v:%d", 1700000010+i)
	}
	missingKeys := make([]string, 0)
	for k, want := range expected {
		if f3.AppProperties[k] != want {
			missingKeys = append(missingKeys, k)
		}
	}
	r.note("3. concurrent 6-client PATCHes: %d errors, %d/%d keys survived (missing: %v)",
		errCount, len(expected)-len(missingKeys), len(expected), missingKeys)
	r.decide(errCount == 0 && len(missingKeys) == 0)

	// Sub-check 4: Selective null deletion + feed.
	token, err = e.a.startPageToken(ctx)
	if err != nil {
		return err
	}
	f4, err := e.a.patchMeta(ctx, folder.ID, map[string]any{
		"appProperties": map[string]any{"vsp_c1": nil},
	}, nil)
	if err != nil {
		return err
	}
	_, hasC1 := f4.AppProperties["vsp_c1"]
	c4, _, wait4, err := waitFeedTimeout(ctx, e.a, token, 30*time.Second, func(c change) bool {
		if c.FileID != folder.ID || c.File == nil {
			return false
		}
		_, stillHasC1 := c.File.AppProperties["vsp_c1"]
		return !stillHasC1 && c.File.AppProperties["vsp_c2"] == "e:1700000002"
	})
	if err != nil {
		return err
	}
	if c4 == nil {
		r.note("4. null delete feed entry: not seen within 30s (response hasC1=%v, c2=%q)",
			hasC1, f4.AppProperties["vsp_c2"])
	} else {
		r.note("4. null delete: vsp_c1 removed while vsp_c2 kept; feed arrived in %s", wait4.Round(time.Millisecond))
	}
	r.decide(!hasC1 && f4.AppProperties["vsp_c2"] == "e:1700000002" && c4 != nil)

	// Sub-check 5: Same-value / no-op PATCH (informational only).
	token, err = e.a.startPageToken(ctx)
	if err != nil {
		return err
	}
	beforeVer := f4.Version
	beforeMod := f4.ModifiedTime
	f5, err := e.a.patchMeta(ctx, folder.ID, map[string]any{
		"appProperties": map[string]any{"vsp_c2": "e:1700000002"},
	}, nil)
	if err != nil {
		return err
	}
	c5, _, wait5, err := waitFeedTimeout(ctx, e.a, token, 10*time.Second, func(c change) bool {
		return c.FileID == folder.ID
	})
	if err != nil {
		return err
	}
	r.note("5. no-op PATCH (informational): version %s->%s, modifiedTime %s->%s, feed entry=%v (%s)",
		beforeVer, f5.Version, beforeMod, f5.ModifiedTime, c5 != nil, wait5.Round(time.Millisecond))

	// Sub-check 6: 124-byte UTF-8 limit, 30-key limit, and atomic prune-and-insert at cap.
	limFolder, err := e.a.createFolder(ctx, e.root, "v7-limits")
	if err != nil {
		return err
	}
	expectAPIError := func(err error) (bool, string) {
		if err == nil {
			return false, "unexpected 200 OK"
		}
		var ae *apiError
		if errors.As(err, &ae) {
			return true, fmt.Sprintf("HTTP %d (%s)", ae.status, strings.Join(strings.Fields(ae.body), " "))
		}
		return false, fmt.Sprintf("non-API error: %v", err)
	}

	// 6a. Byte limits: k124 (4B) + 120B = 124B; k125 (4B) + 121B = 125B; ku (2B) + 40*"✓" (120B) = 122B; ku2 (3B) + 41*"✓" (123B) = 126B.
	_, err124 := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"k124": strings.Repeat("a", 120)},
	}, nil)
	_, err125Raw := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"k125": strings.Repeat("a", 121)},
	}, nil)
	ok125Fail, detail125 := expectAPIError(err125Raw)

	_, errU122 := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"ku": strings.Repeat("✓", 40)},
	}, nil)
	_, errU126Raw := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"ku2": strings.Repeat("✓", 41)},
	}, nil)
	okU126Fail, detailU126 := expectAPIError(errU126Raw)

	r.note("6a. byte limits: 124B ASCII err=%v, 125B ASCII=%s; 122B UTF-8 err=%v, 126B UTF-8=%s",
		err124, detail125, errU122, detailU126)

	// Clear test keys before key-count limit tests.
	if _, err := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"k124": nil, "ku": nil},
	}, nil); err != nil {
		return err
	}

	// 6b. Key count limit (30 keys max).
	thirty := make(map[string]any, 30)
	for i := 1; i <= 30; i++ {
		thirty[fmt.Sprintf("k%02d", i)] = "1"
	}
	f30, err30 := e.a.patchMeta(ctx, limFolder.ID, map[string]any{"appProperties": thirty}, nil)
	_, err31Raw := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"k31": "1"},
	}, nil)
	ok31Fail, detail31 := expectAPIError(err31Raw)

	// 6c. Atomic prune-and-insert at cap: {"k01": nil, "k31": "1"} (informational).
	fPrune, errPrune := e.a.patchMeta(ctx, limFolder.ID, map[string]any{
		"appProperties": map[string]any{"k01": nil, "k31": "1"},
	}, nil)
	if errPrune == nil {
		_, hasK01 := fPrune.AppProperties["k01"]
		r.note("6b/c. key cap: 30 keys len=%d (err=%v); 31st=%s; atomic prune+insert=200 OK (len=%d, hasK01=%v, k31=%q)",
			len(f30.AppProperties), err30, detail31, len(fPrune.AppProperties), hasK01, fPrune.AppProperties["k31"])
	} else {
		_, detailPrune := expectAPIError(errPrune)
		r.note("6b/c. key cap: 30 keys len=%d (err=%v); 31st=%s; atomic prune+insert=%s",
			len(f30.AppProperties), err30, detail31, detailPrune)
	}

	r.decide(err124 == nil && ok125Fail && errU122 == nil && okU126Fail &&
		err30 == nil && len(f30.AppProperties) == 30 && ok31Fail)
	return nil
}
