package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/foisalislambd/openbackup/internal/hash"
	"github.com/foisalislambd/openbackup/internal/version"
)

// Client is the agent-side HTTP client. It is safe for concurrent use and
// retries idempotent requests, which is the whole reason the protocol is
// content-addressed: a retried chunk upload can never corrupt anything.
type Client struct {
	baseURL *url.URL
	http    *http.Client
	// token is atomic: SetToken (right after enrolment) races with in-flight
	// requests from other goroutines, and Client promises concurrent use.
	token atomic.Value // string

	// MaxRetries bounds the retry loop for transient failures. Set before
	// first use; mutating it concurrently with requests is not supported.
	MaxRetries int
	// Backoff is the initial retry delay, doubled per attempt (capped).
	Backoff time.Duration
	// Limiter, when set, paces upload bytes.
	Limiter Limiter
}

func (c *Client) deviceToken() string {
	if v := c.token.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// Limiter paces outgoing bytes so backups never saturate a home connection.
type Limiter interface {
	// Wait blocks until n bytes may be sent, or ctx is done.
	Wait(ctx context.Context, n int) error
}

// APIError is a structured non-2xx response.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("server returned %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("server returned %d: %s", e.StatusCode, e.Message)
}

// Retryable reports whether the request may be retried as-is.
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// IsAuthError reports whether err means the device credentials are no longer
// valid, in which case the agent should stop and ask to be re-enrolled.
func IsAuthError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden
	}
	return false
}

// IsQuotaError reports whether the account is out of space.
func IsQuotaError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == CodeQuotaExceeded
}

// IsEncryptionRequired reports whether the server rejected plaintext data.
func IsEncryptionRequired(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == CodeEncryptionRequired
}

// IsConnectivityError reports whether msg looks like a network / DNS failure
// rather than a permanent backup problem (quota, corrupt data, etc.).
func IsConnectivityError(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	needles := []string{
		"no such host",
		"server misbehaving",
		"dial tcp",
		"connect: connection refused",
		"connection refused",
		"connection reset",
		"i/o timeout",
		"tls handshake",
		"tls: ",
		"x509:",
		"certificate verify",
		"network is unreachable",
		"temporary failure in name resolution",
		"name or service not known",
		"unexpected eof",
		"broken pipe",
		"http2: client connection lost",
		"connection timed out",
		"timeout awaiting response",
		"wsarecv",
		"wsasend",
		"forcibly closed",
		"failed to respond",
		"lookup ",
		"context deadline exceeded",
		"client.timeout exceeded",
	}
	for _, n := range needles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// NewClient builds a client for a server base URL such as
// https://backup.example.com.
func NewClient(baseURL, token string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil {
		return nil, fmt.Errorf("api: invalid server URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("api: server URL must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("api: server URL %q has no host", baseURL)
	}
	if u.User != nil {
		// Credentials in the URL would be sent as Basic auth to whatever the
		// URL (or a redirect from it) points at, and echoed by BaseURL/logs.
		return nil, errors.New("api: server URL must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		// Request paths are appended to the base; a query or fragment would
		// corrupt every request URL built from it.
		return nil, errors.New("api: server URL must not contain a query or fragment")
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// A handful of connections is enough; more would just add memory and
		// compete with whatever the user is actually doing.
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
		// Bound the wait for response headers so a server (or middlebox)
		// that accepts the connection and then says nothing cannot hang the
		// agent forever when the caller's context has no deadline. Generous,
		// because headers arrive after a chunk upload finishes on slow links.
		ResponseHeaderTimeout: 10 * time.Minute,
		ForceAttemptHTTP2:     true,
	}
	client := &Client{
		baseURL: u,
		http: &http.Client{
			Transport: transport,
			// Redirects: a same-origin redirect (http->https upgrade behind a
			// proxy, a moved path) is legitimate; anything else would carry
			// the device token and, on 307/308, the request body — chunk
			// plaintext included — to a different origin or down to plaintext
			// http. Go strips Authorization only for some cross-host cases
			// (not subdomains), so enforce the origin here.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("api: too many redirects")
				}
				orig := via[0].URL
				if req.URL.Host != orig.Host {
					return fmt.Errorf("api: refusing cross-host redirect to %s", req.URL.Host)
				}
				if orig.Scheme == "https" && req.URL.Scheme != "https" {
					return errors.New("api: refusing redirect that downgrades https to http")
				}
				return nil
			},
			// No global timeout: a single chunk upload on a slow link can take
			// minutes, and per-request contexts already bound each call.
		},
		MaxRetries: 6,
		Backoff:    time.Second,
	}
	client.token.Store(token)
	return client, nil
}

// SetToken updates the device credentials, used right after enrolment.
func (c *Client) SetToken(token string) { c.token.Store(token) }

// BaseURL returns the configured server URL.
func (c *Client) BaseURL() string { return c.baseURL.String() }

// do performs a request with retries. body must be nil or a byte slice so it
// can be replayed on retry.
//
// Retry rules follow the risk: idempotent methods retry on network errors and
// 5xx, because replaying them cannot duplicate anything. Non-idempotent POSTs
// retry ONLY after an explicit 429 rate-limit answer — the server has told us
// it did nothing with the request — and never for enrolment, which burns a
// one-time join code.
func (c *Client) do(ctx context.Context, method, path string, body []byte, headers map[string]string) (*http.Response, error) {
	backoff := c.Backoff
	if backoff <= 0 {
		backoff = time.Second
	}
	maxAttempts := c.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if !idempotentMethod(method) && path == PathEnroll {
		maxAttempts = 1
	}
	canRetry := func(status int) bool {
		if !idempotentMethod(method) {
			return status == http.StatusTooManyRequests &&
				method == http.MethodPost && path != PathEnroll
		}
		return status == http.StatusTooManyRequests || status >= 500
	}

	var lastErr error
	attempts := 0
	charged := 0 // bytes already admitted by the rate limiter for this body
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := backoff
			var apiErr *APIError
			if errors.As(lastErr, &apiErr) && apiErr.RetryAfter > 0 {
				delay = apiErr.RetryAfter
			}
			if delay > 2*time.Minute {
				delay = 2 * time.Minute
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
			// Cap the backoff so a device that was offline overnight still
			// reconnects within a minute of the link coming back.
			if backoff < time.Minute {
				backoff *= 2
			}
		}
		attempts++

		var reader io.Reader
		if body != nil {
			// Charge each byte against the rate limiter exactly once, no matter
			// how many times the request is retried; otherwise one flaky chunk
			// upload would consume its budget several times over.
			if c.Limiter != nil && len(body) > charged {
				if err := c.Limiter.Wait(ctx, len(body)-charged); err != nil {
					return nil, err
				}
				charged = len(body)
			}
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL.String()+path, reader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", version.UserAgent())
		req.Header.Set(HeaderProtocol, Version)
		if tok := c.deviceToken(); tok != "" {
			req.Header.Set(HeaderDeviceToken, "Bearer "+tok)
		}
		if body != nil {
			req.ContentLength = int64(len(body))
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !idempotentMethod(method) {
				// The server may or may not have acted; replaying could create
				// a duplicate snapshot or consume a join code.
				return nil, err
			}
			lastErr = err
			continue
		}
		if resp.StatusCode < 300 {
			return resp, nil
		}
		apiErr := parseError(resp)
		resp.Body.Close()
		if !canRetry(apiErr.StatusCode) {
			return nil, apiErr
		}
		lastErr = apiErr
	}
	return nil, fmt.Errorf("api: %s %s failed after %d attempts: %w", method, path, attempts, lastErr)
}

func idempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func parseError(resp *http.Response) *APIError {
	apiErr := &APIError{StatusCode: resp.StatusCode, Message: resp.Status}
	// Error bodies are small; cap the read so a misbehaving proxy cannot make
	// the agent allocate an HTML page of unbounded size.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	var parsed ErrorResponse
	if json.Unmarshal(raw, &parsed) == nil && parsed.Error != "" {
		apiErr.Message = parsed.Error
		apiErr.Code = parsed.Code
	} else if len(raw) > 0 {
		apiErr.Message = strings.TrimSpace(string(raw))
	}
	if v := resp.Header.Get("Retry-After"); v != "" {
		// Seconds form, clamped: a hostile or broken server must not park
		// the agent for years (or overflow the duration) with one header.
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			if secs > 300 {
				secs = 300
			}
			apiErr.RetryAfter = time.Duration(secs) * time.Second
		} else if when, err := http.ParseTime(v); err == nil {
			if d := time.Until(when); d > 0 {
				if d > 5*time.Minute {
					d = 5 * time.Minute
				}
				apiErr.RetryAfter = d
			}
		}
	}
	return apiErr
}

// postJSON sends a JSON request and decodes a JSON response into out, which may
// be nil.
func (c *Client) postJSON(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	headers := map[string]string{"Content-Type": "application/json"}
	if out != nil {
		headers["Accept"] = "application/json"
	}
	resp, err := c.do(ctx, method, path, body, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	// Bound the decode: a hostile or broken server must not OOM the agent
	// with an endless JSON body. 64 MiB is far above any legitimate page of
	// entries this client requests.
	dec := json.NewDecoder(io.LimitReader(resp.Body, 64<<20))
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("api: trailing data in JSON response")
	}
	return nil
}

// Health checks server reachability and protocol compatibility.
func (c *Client) Health(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, PathHealth, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// Enroll exchanges a join token for device credentials.
func (c *Client) Enroll(ctx context.Context, req EnrollRequest) (*EnrollResponse, error) {
	var out EnrollResponse
	if err := c.postJSON(ctx, http.MethodPost, PathEnroll, req, &out); err != nil {
		return nil, err
	}
	if out.DeviceToken == "" {
		return nil, errors.New("api: server returned an empty device token")
	}
	c.SetToken(out.DeviceToken)
	return &out, nil
}

// Heartbeat reports status and collects pending commands.
func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) (*HeartbeatResponse, error) {
	var out HeartbeatResponse
	if err := c.postJSON(ctx, http.MethodPost, PathHeartbeat, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MissingChunks returns the subset of digests the server does not have yet.
func (c *Client) MissingChunks(ctx context.Context, digests []string) ([]string, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	for _, d := range digests {
		if err := hash.Validate(d); err != nil {
			return nil, fmt.Errorf("api: %w", err)
		}
	}
	var out MissingChunksResponse
	if err := c.postJSON(ctx, http.MethodPost, PathChunksMissing, MissingChunksRequest{Digests: digests}, &out); err != nil {
		return nil, err
	}
	return out.Missing, nil
}

// PutChunk uploads one encoded blob. The digest is of the *plaintext*, so the
// server can verify content addressing without the encryption key.
func (c *Client) PutChunk(ctx context.Context, digest string, blob []byte, plainLen int) error {
	if err := hash.Validate(digest); err != nil {
		return fmt.Errorf("api: %w", err)
	}
	if len(blob) == 0 {
		return errors.New("api: refusing to upload an empty chunk blob")
	}
	if plainLen < 0 {
		return fmt.Errorf("api: negative plaintext length %d", plainLen)
	}
	headers := map[string]string{
		"Content-Type":      "application/octet-stream",
		HeaderChunkPlainLen: strconv.Itoa(plainLen),
	}
	resp, err := c.do(ctx, http.MethodPut, PathChunk+digest, blob, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// PutChunks uploads many encoded blobs in one request. On a server that does
// not implement the batch path the caller falls back to PutChunk.
func (c *Client) PutChunks(ctx context.Context, blobs []ChunkBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	var body bytes.Buffer
	body.Grow(ChunkBatchSize(blobs))
	if err := WriteChunkBatch(&body, blobs); err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPut, PathChunkBatch, body.Bytes(), map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// GetChunk downloads one encoded blob, used during restore.
func (c *Client) GetChunk(ctx context.Context, digest string) ([]byte, error) {
	if err := hash.Validate(digest); err != nil {
		return nil, fmt.Errorf("api: %w", err)
	}
	resp, err := c.do(ctx, http.MethodGet, PathChunk+digest, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Chunks are bounded by the policy max size; the limit guards against a
	// hostile or broken server streaming forever. Read one byte past it so
	// an over-limit blob is an error, not a silently truncated chunk that
	// fails decoding (or worse, hash verification) downstream.
	const maxBlob = 64<<20 + 1<<20 // codec plaintext cap plus header/tag overhead
	blob, err := io.ReadAll(io.LimitReader(resp.Body, maxBlob+1))
	if err != nil {
		return nil, err
	}
	if len(blob) > maxBlob {
		return nil, fmt.Errorf("api: chunk blob exceeds %d bytes", maxBlob)
	}
	return blob, nil
}

// StartSnapshot opens a snapshot and returns the id plus the kind the server
// actually accepted (it may promote an unusable delta request to a full).
func (c *Client) StartSnapshot(ctx context.Context, req StartSnapshotRequest) (StartSnapshotResponse, error) {
	var out StartSnapshotResponse
	if err := c.postJSON(ctx, http.MethodPost, PathSnapshots, req, &out); err != nil {
		return StartSnapshotResponse{}, err
	}
	if out.SnapshotID == "" {
		return StartSnapshotResponse{}, errors.New("api: server returned an empty snapshot id")
	}
	if out.Kind == "" {
		out.Kind = req.Kind
	}
	return out, nil
}

// AddEntries appends a batch of entries to an open snapshot.
func (c *Client) AddEntries(ctx context.Context, snapshotID string, req AddEntriesRequest) error {
	return c.postJSON(ctx, http.MethodPost, PathSnapshots+"/"+url.PathEscape(snapshotID)+PathSnapshotEntry, req, nil)
}

// CompleteSnapshot closes a snapshot.
func (c *Client) CompleteSnapshot(ctx context.Context, snapshotID string, req CompleteSnapshotRequest) error {
	return c.postJSON(ctx, http.MethodPost, PathSnapshots+"/"+url.PathEscape(snapshotID)+PathSnapshotFinish, req, nil)
}

// ListSnapshots returns this device's snapshots, newest first.
func (c *Client) ListSnapshots(ctx context.Context) ([]Snapshot, error) {
	var out struct {
		Snapshots []Snapshot `json:"snapshots"`
	}
	if err := c.postJSON(ctx, http.MethodGet, PathSnapshots, nil, &out); err != nil {
		return nil, err
	}
	return out.Snapshots, nil
}

// FileVersion is one distinct appearance of a path across backups.
type FileVersion struct {
	Snapshot Snapshot `json:"snapshot"`
	Entry    Entry    `json:"entry"`
}

// FileVersions lists distinct content versions of a path on this device.
func (c *Client) FileVersions(ctx context.Context, path string, limit int) ([]FileVersion, error) {
	q := url.Values{}
	q.Set("path", path)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out struct {
		Versions []FileVersion `json:"versions"`
	}
	if err := c.postJSON(ctx, http.MethodGet, PathFileVersions+"?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	if out.Versions == nil {
		return []FileVersion{}, nil
	}
	return out.Versions, nil
}

// EntryQuery selects a page of snapshot entries.
type EntryQuery struct {
	// Prefix limits the result to one path and everything under it.
	Prefix string
	// Cursor continues a previous page.
	Cursor string
	Limit  int
	// DirectOnly asks for the immediate children of Prefix only, which is what a
	// folder-by-folder browser wants. Restores need the full subtree.
	DirectOnly bool
}

// SnapshotEntries fetches a page of entries for restore. An empty nextCursor in
// the response means the tree is complete.
func (c *Client) SnapshotEntries(ctx context.Context, snapshotID string, query EntryQuery) ([]Entry, string, error) {
	q := url.Values{}
	if query.Prefix != "" {
		q.Set("prefix", query.Prefix)
	}
	if query.Cursor != "" {
		q.Set("cursor", query.Cursor)
	}
	if query.Limit > 0 {
		q.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.DirectOnly {
		q.Set("children", "1")
	}
	path := PathSnapshots + "/" + url.PathEscape(snapshotID) + PathSnapshotEntry
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out struct {
		Entries    []Entry `json:"entries"`
		NextCursor string  `json:"next_cursor"`
	}
	if err := c.postJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, "", err
	}
	return out.Entries, out.NextCursor, nil
}

// PutEscrow stores the passphrase-wrapped master key.
func (c *Client) PutEscrow(ctx context.Context, e Escrow) error {
	return c.postJSON(ctx, http.MethodPut, PathKeyEscrow, e, nil)
}

// GetEscrow fetches the wrapped master key, if the account has one.
func (c *Client) GetEscrow(ctx context.Context) (*Escrow, error) {
	var out Escrow
	if err := c.postJSON(ctx, http.MethodGet, PathKeyEscrow, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SendEvents uploads log events for the dashboard activity feed. Event delivery
// is best effort: losing a log line must never fail a backup.
func (c *Client) SendEvents(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	return c.postJSON(ctx, http.MethodPost, PathEvents, EventsRequest{Events: events}, nil)
}
