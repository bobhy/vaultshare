package gdrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"vaultshare/go/syncstate"
)

const (
	multipartUploadLimit      = 5 * 1024 * 1024 // 5 MiB
	defaultResumableChunkSize = 4 * 1024 * 1024 // 4 MiB (multiple of 256 KiB)
	resumableSessionRestarts  = 2
)

var errSessionExpired = errors.New("gdrive: resumable upload session expired")

type generateIDsResponse struct {
	IDs []string `json:"ids"`
}

func (c *Client) generateFileID(ctx context.Context) (string, error) {
	reqURL := fmt.Sprintf("%s/files/generateIds?count=1&space=drive&type=files", c.apiBase)
	status, body, err := c.doAuthenticated(ctx, http.MethodGet, reqURL, nil, nil)
	if err != nil {
		return "", err
	}
	if err := checkStatus(status, body); err != nil {
		return "", err
	}
	var resp generateIDsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("parse generateIds: %w", err)
	}
	if len(resp.IDs) == 0 || resp.IDs[0] == "" {
		return "", errors.New("gdrive: generateIds returned empty list")
	}
	return resp.IDs[0], nil
}

// CreateFile uploads a new file inside parentID using a pre-generated ID and
// per-(parentID, name) single-flight locking to avoid duplicate creation. The
// write stamp travels in the upload's metadata, so content and stamp land in one
// update.
func (c *Client) CreateFile(
	ctx context.Context,
	parentID, name, mimeType string,
	mtimeMs int64,
	data []byte,
	stamp syncstate.Stamp,
) (DriveFile, error) {
	if err := requireNonBlank("parentID", parentID); err != nil {
		return DriveFile{}, err
	}
	if err := requireNonBlank("name", name); err != nil {
		return DriveFile{}, err
	}
	if mimeType == "" {
		mimeType = ContentMimeType(name)
	}
	props, err := writeStampProps(stamp)
	if err != nil {
		return DriveFile{}, err
	}

	unlock, err := c.lockCreate(ctx, parentID, name)
	if err != nil {
		return DriveFile{}, err
	}
	defer unlock()

	existing, err := c.findChildren(ctx, parentID, name, false)
	if err != nil {
		return DriveFile{}, err
	}
	if len(existing) > 0 {
		return DriveFile{}, ErrAlreadyExists
	}

	// Generate ID once before any upload/retry so 409 Conflict can prove idempotency.
	generatedID, err := c.generateFileID(ctx)
	if err != nil {
		return DriveFile{}, err
	}

	meta := map[string]any{
		"id":            generatedID,
		"name":          name,
		"parents":       []string{parentID},
		"mimeType":      mimeType,
		"appProperties": props,
	}
	if mtimeMs > 0 {
		meta["modifiedTime"] = formatDriveTime(mtimeMs)
	}

	var status int
	var respBody []byte
	var upErr error
	if len(data) <= multipartUploadLimit {
		reqURL := fmt.Sprintf("%s/files?uploadType=multipart&fields=%s", c.uploadBase, url.QueryEscape(fileFields))
		status, respBody, upErr = c.uploadMultipart(ctx, http.MethodPost, reqURL, meta, mimeType, data)
	} else {
		reqURL := fmt.Sprintf("%s/files?uploadType=resumable&fields=%s", c.uploadBase, url.QueryEscape(fileFields))
		status, respBody, upErr = c.uploadResumable(ctx, http.MethodPost, reqURL, meta, mimeType, data)
	}

	if upErr != nil {
		return DriveFile{}, upErr
	}
	if status == http.StatusConflict {
		got, found, getErr := c.GetFileMeta(ctx, generatedID)
		if getErr == nil && found && !got.Trashed && got.ByteSize() == int64(len(data)) {
			sum := md5.Sum(data)
			if strings.EqualFold(got.MD5Checksum, hex.EncodeToString(sum[:])) {
				return got, nil
			}
		}
	}
	if err := checkStatus(status, respBody); err != nil {
		return DriveFile{}, err
	}
	var created DriveFile
	if err := json.Unmarshal(respBody, &created); err != nil {
		return DriveFile{}, fmt.Errorf("parse created Drive file: %w", err)
	}
	return created, nil
}

// UpdateFile overwrites an existing Drive file's content and modifiedTime. The
// same request writes the write stamp and clears any trash stamp.
func (c *Client) UpdateFile(
	ctx context.Context,
	fileID, mimeType string,
	mtimeMs int64,
	data []byte,
	stamp syncstate.Stamp,
) (DriveFile, error) {
	if err := requireNonBlank("fileID", fileID); err != nil {
		return DriveFile{}, err
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	props, err := writeStampProps(stamp)
	if err != nil {
		return DriveFile{}, err
	}
	meta := map[string]any{"appProperties": props}
	if mtimeMs > 0 {
		meta["modifiedTime"] = formatDriveTime(mtimeMs)
	}

	var status int
	var respBody []byte
	if len(data) <= multipartUploadLimit {
		reqURL := fmt.Sprintf("%s/files/%s?uploadType=multipart&fields=%s", c.uploadBase, url.PathEscape(fileID), url.QueryEscape(fileFields))
		status, respBody, err = c.uploadMultipart(ctx, http.MethodPatch, reqURL, meta, mimeType, data)
	} else {
		reqURL := fmt.Sprintf("%s/files/%s?uploadType=resumable&fields=%s", c.uploadBase, url.PathEscape(fileID), url.QueryEscape(fileFields))
		status, respBody, err = c.uploadResumable(ctx, http.MethodPatch, reqURL, meta, mimeType, data)
	}
	if err != nil {
		return DriveFile{}, err
	}
	if err := checkStatus(status, respBody); err != nil {
		return DriveFile{}, err
	}
	var updated DriveFile
	if err := json.Unmarshal(respBody, &updated); err != nil {
		return DriveFile{}, fmt.Errorf("parse updated Drive file: %w", err)
	}
	return updated, nil
}

func (c *Client) uploadMultipart(
	ctx context.Context,
	method, reqURL string,
	meta map[string]any,
	mimeType string,
	data []byte,
) (int, []byte, error) {
	body, contentType, err := buildMultipartRelated(meta, data, mimeType)
	if err != nil {
		return 0, nil, err
	}
	return c.doAuthenticated(ctx, method, reqURL, map[string]string{"Content-Type": contentType}, body)
}

func (c *Client) uploadResumable(
	ctx context.Context,
	method, initURL string,
	meta map[string]any,
	mimeType string,
	data []byte,
) (int, []byte, error) {
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return 0, nil, err
	}
	chunkSize := c.chunkSize
	if chunkSize <= 0 {
		chunkSize = defaultResumableChunkSize
	}

	for range resumableSessionRestarts {
		sessionURI, status, body, err := c.initResumableSession(ctx, method, initURL, metaBytes, mimeType, len(data))
		if err != nil {
			return 0, nil, err
		}
		if status == http.StatusConflict || status >= 400 {
			return status, body, nil
		}
		status, body, err = c.streamResumableChunks(ctx, sessionURI, data, chunkSize)
		if errors.Is(err, errSessionExpired) {
			continue
		}
		return status, body, err
	}
	return 0, nil, errSessionExpired
}

func (c *Client) initResumableSession(
	ctx context.Context,
	method, initURL string,
	metaBytes []byte,
	mimeType string,
	totalLen int,
) (string, int, []byte, error) {
	for attempt := 1; attempt <= c.retry.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", 0, nil, ctx.Err()
		}
		token, err := c.auth.AccessToken(ctx)
		if err != nil {
			return "", 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, initURL, bytes.NewReader(metaBytes))
		if err != nil {
			return "", 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		req.Header.Set("X-Upload-Content-Type", mimeType)
		req.Header.Set("X-Upload-Content-Length", strconv.Itoa(totalLen))

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil || attempt >= c.retry.MaxAttempts {
				return "", 0, nil, err
			}
			if sleepErr := c.retry.Sleep(ctx, c.backoffDelay(attempt, nil)); sleepErr != nil {
				return "", 0, nil, sleepErr
			}
			continue
		}
		c.recordServerDate(resp.Header)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized && attempt == 1 {
			c.auth.Invalidate()
			continue
		}
		if isRetryableResponse(resp.StatusCode, body) && attempt < c.retry.MaxAttempts {
			if sleepErr := c.retry.Sleep(ctx, c.backoffDelay(attempt, resp.Header)); sleepErr != nil {
				return "", 0, nil, sleepErr
			}
			continue
		}
		if resp.StatusCode >= 400 {
			return "", resp.StatusCode, body, nil
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			return "", resp.StatusCode, body, errors.New("gdrive: resumable init missing Location header")
		}
		return loc, resp.StatusCode, body, nil
	}
	return "", 0, nil, errors.New("gdrive: resumable init failed after retries")
}

// streamResumableChunks sends data to an open resumable session, following
// Drive's resumable-upload protocol (developers.google.com/workspace/drive/api/
// guides/manage-uploads): each 308 reply's Range header says how much Drive
// holds (no Range: nothing, start again at 0); after an interrupted request or a
// retryable error (5xx, 429, rate-limit 403) the client asks Drive for its
// offset and resumes from there, and a 200/201 to that query means the upload
// already completed. A 2xx is success even if ctx was cancelled as it arrived:
// Drive has the content, and the caller must record it. A request that makes
// no progress is followed by a backoff; the upload gives up after
// c.retry.MaxAttempts such requests in a row, or after Drive has lost bytes it
// had acknowledged that many times.
func (c *Client) streamResumableChunks(ctx context.Context, sessionURI string, data []byte, chunkSize int) (int, []byte, error) {
	total := len(data)
	// acked is the most Drive has ever said it holds; stalls counts requests in a
	// row that didn't move offset forward; losses counts replies holding less
	// than acked.
	offset, acked, stalls, losses := 0, 0, 0, 0
	for {
		end := min(offset+chunkSize, total)
		hdrs := map[string]string{
			"Content-Range": fmt.Sprintf("bytes %d-%d/%d", offset, end-1, total),
		}
		if total == 0 {
			hdrs["Content-Range"] = "bytes */0"
		}

		// Pre-authorized session URI: omit Authorization header on chunk PUTs.
		status, body, respHdrs, err := c.putOnce(ctx, sessionURI, hdrs, data[offset:end])
		if err == nil && status >= 200 && status < 300 {
			return status, body, nil
		}
		if err != nil && ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		next, backedOff := offset, false
		switch {
		case err == nil && (status == http.StatusNotFound || status == http.StatusGone):
			return 0, nil, errSessionExpired
		case err == nil && status == http.StatusPermanentRedirect:
			if next, err = rangeNextOffset(respHdrs.Get("Range"), total); err != nil {
				return 0, nil, err
			}
		case err == nil && !isRetryableResponse(status, body):
			return status, body, nil
		default:
			// Interrupted, or a retryable error: back off, then ask Drive how much
			// it holds rather than assume either way.
			if err == nil {
				err = &APIError{StatusCode: status, Message: fmt.Sprintf("Drive upload transient error (%d)", status)}
			}
			if stalls+1 >= c.retry.MaxAttempts {
				return 0, nil, err
			}
			if sleepErr := c.retry.Sleep(ctx, c.backoffDelay(stalls+1, respHdrs)); sleepErr != nil {
				return 0, nil, sleepErr
			}
			backedOff = true
			qStatus, qBody, qNext, qErr := c.queryResumableOffset(ctx, sessionURI, total)
			switch {
			case errors.Is(qErr, errSessionExpired):
				return 0, nil, errSessionExpired
			case qErr != nil:
				// Unknown how much Drive holds: resend the same chunk; Drive
				// accepts bytes it already has.
			case qStatus == http.StatusOK || qStatus == http.StatusCreated:
				return qStatus, qBody, nil
			default:
				next = qNext
			}
		}
		if next < acked {
			losses++
			if losses >= c.retry.MaxAttempts {
				return 0, nil, fmt.Errorf("gdrive: resumable upload: Drive lost bytes it had acknowledged %d times", losses)
			}
		}
		acked = max(acked, next)
		if next > offset {
			stalls = 0
		} else {
			stalls++
			if stalls >= c.retry.MaxAttempts {
				return 0, nil, fmt.Errorf("gdrive: resumable upload made no progress at byte %d of %d", offset, total)
			}
			if !backedOff {
				if sleepErr := c.retry.Sleep(ctx, c.backoffDelay(stalls, respHdrs)); sleepErr != nil {
					return 0, nil, sleepErr
				}
			}
		}
		offset = next
	}
}

// putOnce sends one chunk PUT without retrying: a failed chunk is resumed from
// the offset Drive reports, not resent blindly.
func (c *Client) putOnce(
	ctx context.Context,
	reqURL string,
	headers map[string]string,
	body []byte,
) (int, []byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	c.recordServerDate(resp.Header)
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, respBody, resp.Header, nil
}

// queryResumableOffset asks Drive for the session's status with an empty PUT.
// A 200/201 means the upload completed (body: the file's metadata); a 308's
// Range gives the next offset (no Range: 0); 404/410 means the session expired.
func (c *Client) queryResumableOffset(ctx context.Context, sessionURI string, total int) (status int, body []byte, next int, err error) {
	status, body, hdrs, err := c.putOnce(ctx, sessionURI, map[string]string{
		"Content-Range": fmt.Sprintf("bytes */%d", total),
	}, nil)
	if err != nil {
		return 0, nil, 0, err
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		return status, body, total, nil
	case http.StatusNotFound, http.StatusGone:
		return status, nil, 0, errSessionExpired
	case http.StatusPermanentRedirect:
		next, err = rangeNextOffset(hdrs.Get("Range"), total)
		return status, nil, next, err
	default:
		return status, nil, 0, &APIError{StatusCode: status, Message: fmt.Sprintf("Drive upload status query failed (%d)", status)}
	}
}

// rangeNextOffset is the byte after the last one a 308's Range header (e.g.
// "bytes=0-1023") says Drive holds: 0 when the header is absent (nothing
// received). An offset past total or a malformed header is an error.
func rangeNextOffset(rangeHeader string, total int) (int, error) {
	if strings.TrimSpace(rangeHeader) == "" {
		return 0, nil
	}
	idx := strings.LastIndexByte(rangeHeader, '-')
	if idx < 0 {
		return 0, fmt.Errorf("gdrive: malformed upload Range %q", rangeHeader)
	}
	end, err := strconv.Atoi(strings.TrimSpace(rangeHeader[idx+1:]))
	if err != nil || end < 0 || end+1 > total {
		return 0, fmt.Errorf("gdrive: upload Range %q outside a %d-byte file", rangeHeader, total)
	}
	return end + 1, nil
}

func buildMultipartRelated(meta map[string]any, data []byte, mimeType string) ([]byte, string, error) {
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	metaHeader := textproto.MIMEHeader{}
	metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
	metaPart, err := mw.CreatePart(metaHeader)
	if err != nil {
		return nil, "", err
	}
	if _, err := metaPart.Write(metaBytes); err != nil {
		return nil, "", err
	}

	mediaHeader := textproto.MIMEHeader{}
	mediaHeader.Set("Content-Type", mimeType)
	mediaPart, err := mw.CreatePart(mediaHeader)
	if err != nil {
		return nil, "", err
	}
	if _, err := mediaPart.Write(data); err != nil {
		return nil, "", err
	}

	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "multipart/related; boundary=" + mw.Boundary(), nil
}

func formatDriveTime(mtimeMs int64) string {
	return time.UnixMilli(mtimeMs).UTC().Format(time.RFC3339Nano)
}
