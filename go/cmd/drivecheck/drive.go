//go:build livedrive

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"vaultshare/go/gdrive"
)

const (
	apiBase    = "https://www.googleapis.com/drive/v3"
	uploadBase = "https://www.googleapis.com/upload/drive/v3"

	// fileFields is the projection every check reads: the plugin's fields plus the
	// ones the multi-client design adds (explicitlyTrashed, appProperties) and
	// `version`, which is reported for information.
	fileFields = "id,name,mimeType,parents,trashed,explicitlyTrashed,modifiedTime,md5Checksum,headRevisionId,version,appProperties"

	maxAttempts       = 4
	multipartBoundary = "vaultshare-drivecheck-boundary"
)

// file is the subset of a Drive file resource the checks look at.
type file struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Parents           []string          `json:"parents"`
	Trashed           bool              `json:"trashed"`
	ExplicitlyTrashed bool              `json:"explicitlyTrashed"`
	ModifiedTime      string            `json:"modifiedTime"`
	MD5               string            `json:"md5Checksum"`
	Head              string            `json:"headRevisionId"`
	Version           string            `json:"version"`
	AppProperties     map[string]string `json:"appProperties"`
}

// revision is one entry of revisions.list.
type revision struct {
	ID          string `json:"id"`
	KeepForever bool   `json:"keepForever"`
	MD5         string `json:"md5Checksum"`
}

// change is one entry of changes.list.
type change struct {
	FileID  string `json:"fileId"`
	Removed bool   `json:"removed"`
	Time    string `json:"time"`
	File    *file  `json:"file"`
}

// apiError is a non-2xx Drive response.
type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Drive returned %d: %s", e.status, strings.Join(strings.Fields(e.body), " "))
}

// api is a minimal authenticated Drive v3 REST helper.
type api struct {
	hc *http.Client
	tm *gdrive.TokenManager
}

// do sends one request, retrying rate limits and server errors a few times, and
// returns the raw status so a check can inspect an expected failure.
func (a *api) do(ctx context.Context, method, u string, hdr map[string]string, body []byte) (int, http.Header, []byte, error) {
	for attempt := 1; ; attempt++ {
		tok, err := a.tm.AccessToken(ctx)
		if err != nil {
			return 0, nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := a.hc.Do(req)
		var respBody []byte
		if err == nil {
			respBody, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		retry := err != nil
		if err == nil {
			limited := resp.StatusCode == http.StatusForbidden && bytes.Contains(respBody, []byte("ateLimitExceeded"))
			retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || limited
		}
		if !retry || attempt >= maxAttempts {
			if err != nil {
				return 0, nil, nil, err
			}
			return resp.StatusCode, resp.Header, respBody, nil
		}
		select {
		case <-ctx.Done():
			return 0, nil, nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

// call is do for the common case: a JSON response decoded into out, any non-2xx an error.
func (a *api) call(ctx context.Context, method, u string, hdr map[string]string, body []byte, out any) error {
	status, _, respBody, err := a.do(ctx, method, u, hdr, body)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return &apiError{status: status, body: string(respBody)}
	}
	if out == nil || len(respBody) == 0 {
		return nil
	}
	return json.Unmarshal(respBody, out)
}

func jsonHeader() map[string]string {
	return map[string]string{"Content-Type": "application/json; charset=UTF-8"}
}

func fileURL(base, id string, q url.Values) string {
	if q == nil {
		q = url.Values{}
	}
	q.Set("fields", fileFields)
	u := base + "/files"
	if id != "" {
		u += "/" + url.PathEscape(id)
	}
	return u + "?" + q.Encode()
}

// multipartBody builds a multipart/related upload body: JSON metadata, then media.
func multipartBody(meta any, mime string, data []byte) ([]byte, map[string]string, error) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "--%s\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n%s\r\n", multipartBoundary, metaJSON)
	fmt.Fprintf(&b, "--%s\r\nContent-Type: %s\r\n\r\n", multipartBoundary, mime)
	b.Write(data)
	fmt.Fprintf(&b, "\r\n--%s--", multipartBoundary)
	return b.Bytes(), map[string]string{"Content-Type": "multipart/related; boundary=" + multipartBoundary}, nil
}

func (a *api) accountEmail(ctx context.Context) (string, error) {
	var out struct {
		User struct {
			Email string `json:"emailAddress"`
		} `json:"user"`
	}
	err := a.call(ctx, http.MethodGet, apiBase+"/about?fields=user(emailAddress)", nil, nil, &out)
	return out.User.Email, err
}

func (a *api) createFolder(ctx context.Context, parent, name string) (file, error) {
	body, _ := json.Marshal(map[string]any{"name": name, "mimeType": gdrive.FolderMimeType, "parents": []string{parent}})
	var f file
	return f, a.call(ctx, http.MethodPost, fileURL(apiBase, "", nil), jsonHeader(), body, &f)
}

// createFile uploads a new file with content in one multipart request.
func (a *api) createFile(ctx context.Context, parent, name, mime string, data []byte) (file, error) {
	body, hdr, err := multipartBody(map[string]any{"name": name, "parents": []string{parent}}, mime, data)
	if err != nil {
		return file{}, err
	}
	var f file
	return f, a.call(ctx, http.MethodPost, fileURL(uploadBase, "", url.Values{"uploadType": {"multipart"}}), hdr, body, &f)
}

// updateContent replaces a file's content and, in the same multipart request,
// applies meta (may be an empty map). q carries extra query parameters such as
// keepRevisionForever.
func (a *api) updateContent(ctx context.Context, id, mime string, data []byte, meta map[string]any, q url.Values) (file, error) {
	if meta == nil {
		meta = map[string]any{}
	}
	if q == nil {
		q = url.Values{}
	}
	q.Set("uploadType", "multipart")
	body, hdr, err := multipartBody(meta, mime, data)
	if err != nil {
		return file{}, err
	}
	var f file
	return f, a.call(ctx, http.MethodPatch, fileURL(uploadBase, id, q), hdr, body, &f)
}

// patchMeta is a metadata-only files.update.
func (a *api) patchMeta(ctx context.Context, id string, meta map[string]any, q url.Values) (file, error) {
	body, err := json.Marshal(meta)
	if err != nil {
		return file{}, err
	}
	var f file
	return f, a.call(ctx, http.MethodPatch, fileURL(apiBase, id, q), jsonHeader(), body, &f)
}

func (a *api) getFile(ctx context.Context, id string) (file, error) {
	var f file
	return f, a.call(ctx, http.MethodGet, fileURL(apiBase, id, nil), nil, nil, &f)
}

func (a *api) deleteFile(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodDelete, apiBase+"/files/"+url.PathEscape(id), nil, nil, nil)
}

func (a *api) listRevisions(ctx context.Context, id string) ([]revision, error) {
	var out struct {
		Revisions []revision `json:"revisions"`
	}
	u := apiBase + "/files/" + url.PathEscape(id) + "/revisions?pageSize=1000&fields=" +
		url.QueryEscape("revisions(id,keepForever,md5Checksum)")
	return out.Revisions, a.call(ctx, http.MethodGet, u, nil, nil, &out)
}

// downloadRevision returns the raw status and body of revisions.get?alt=media.
func (a *api) downloadRevision(ctx context.Context, id, rev string) (int, []byte, error) {
	u := apiBase + "/files/" + url.PathEscape(id) + "/revisions/" + url.PathEscape(rev) + "?alt=media"
	status, _, body, err := a.do(ctx, http.MethodGet, u, nil, nil)
	return status, body, err
}

func (a *api) startPageToken(ctx context.Context) (string, error) {
	var out struct {
		Token string `json:"startPageToken"`
	}
	return out.Token, a.call(ctx, http.MethodGet, apiBase+"/changes/startPageToken", nil, nil, &out)
}

// listChanges drains the feed from token and returns the entries and the token to
// continue from, with the same query the plugin uses.
func (a *api) listChanges(ctx context.Context, token string) ([]change, string, error) {
	var all []change
	for {
		q := url.Values{}
		q.Set("pageToken", token)
		q.Set("includeRemoved", "true")
		q.Set("spaces", "drive")
		q.Set("pageSize", "1000")
		q.Set("fields", "nextPageToken,newStartPageToken,changes(fileId,removed,time,file("+fileFields+"))")
		var page struct {
			Next     string   `json:"nextPageToken"`
			NewStart string   `json:"newStartPageToken"`
			Changes  []change `json:"changes"`
		}
		if err := a.call(ctx, http.MethodGet, apiBase+"/changes?"+q.Encode(), nil, nil, &page); err != nil {
			return nil, "", err
		}
		all = append(all, page.Changes...)
		if page.Next == "" {
			return all, page.NewStart, nil
		}
		token = page.Next
	}
}

// startResumableUpdate opens a resumable session that would replace id's content
// with total bytes, and returns the session URI.
func (a *api) startResumableUpdate(ctx context.Context, id, mime string, total int) (string, error) {
	hdr := jsonHeader()
	hdr["X-Upload-Content-Type"] = mime
	hdr["X-Upload-Content-Length"] = strconv.Itoa(total)
	status, respHdr, body, err := a.do(ctx, http.MethodPatch,
		fileURL(uploadBase, id, url.Values{"uploadType": {"resumable"}}), hdr, []byte("{}"))
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || respHdr.Get("Location") == "" {
		return "", &apiError{status: status, body: string(body)}
	}
	return respHdr.Get("Location"), nil
}

// putRange sends bytes [from, from+len(part)) of a total-byte upload to a session.
// A reader that fails part-way can be passed to simulate a dropped connection.
func (a *api) putRange(ctx context.Context, session string, body io.Reader, from, n, total int) (int, http.Header, []byte, error) {
	tok, err := a.tm.AccessToken(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session, body)
	if err != nil {
		return 0, nil, nil, err
	}
	req.ContentLength = int64(n)
	req.Header.Set("Authorization", "Bearer "+tok)
	if n == 0 {
		req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	} else {
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, from+n-1, total))
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, respBody, err
}
