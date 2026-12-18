// Package orchestrator is the HTTP client for the orchestrator API (pkg/protocol).
//
// OWNER: agent B. Keep the exported API stable (additions are fine).
//
// Design rules:
//   - The client does NOT retry on its own. Callers own retry policy because
//     only they know what is safe: sync is periodic anyway, finalize is retried
//     from the durable outbox, progress is best effort. (Blind retries of POST
//     /sync can duplicate job assignments.)
//   - One shared http.Transport with keep-alive (it is a LAN: reuse the
//     connection for the frequent sync), short dial timeout, bounded response size.
//   - Every request carries User-Agent, X-Worker-ID, X-Protocol-Version and,
//     if configured, Authorization: Bearer <token>.
//
// Error classification (see the Is* functions): every error is either
// permanent (IsPermanent: the request can never succeed as sent) or retryable
// (IsRetryable). Anything not provably permanent counts as retryable, because
// for this worker dropping a finished result is far worse than retrying it.
package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Operation names used in StatusError.Op.
const (
	OpRegister = "register"
	OpSync     = "sync"
	OpUpdate   = "update"
	OpFinalize = "finalize"
)

const (
	defaultTimeout   = 10 * time.Second
	defaultUserAgent = "transcode-worker"
	// maxResponseBytes bounds how much of a response body is read. Real
	// responses are a few KB; a confused server cannot make us buffer more.
	maxResponseBytes = 4 << 20
	// maxDrainBytes is how much unread body we read to be able to reuse the
	// connection; beyond that it is cheaper to close it.
	maxDrainBytes = 64 << 10
	// maxErrorBody is how much of a non-2xx body is kept in StatusError.
	maxErrorBody = 512
)

// ErrNoBaseURL is returned when a request is made before a base URL is known
// (e.g. orchestrator_url: auto and discovery has not succeeded yet). Retryable.
var ErrNoBaseURL = errors.New("orchestrator address not known yet")

// ErrResponseTooLarge is returned when a 2xx response body exceeds the limit. Retryable.
var ErrResponseTooLarge = errors.New("orchestrator response too large")

// Options configures a Client.
type Options struct {
	// BaseURL is e.g. http://192.168.1.10:8080 (trailing slash tolerated). It
	// may be empty when the address will be discovered later; requests then
	// fail with ErrNoBaseURL until SetBaseURL is called.
	BaseURL   string
	WorkerID  string
	AuthToken string
	UserAgent string
	// Timeout applies to requests whose context has no deadline. Default 10s.
	Timeout time.Duration
	// Transport overrides the HTTP transport (tests, chaos). Optional.
	Transport http.RoundTripper
	Logger    *slog.Logger
}

// Client talks to one orchestrator. Safe for concurrent use.
type Client struct {
	hc        *http.Client
	base      atomic.Pointer[string]
	workerID  string
	auth      string // full Authorization header value, "" if none
	userAgent string
	timeout   time.Duration
	log       *slog.Logger
}

// NewTransport returns the tuned transport used by default: fast failure on a
// dead host, keep-alive for the frequent sync, and no HTTP proxy (the
// orchestrator is on the LAN; a proxy configured for the internet must not
// intercept it).
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   3 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:           4,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        60 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		// Bodies are tiny JSON on a LAN: compression only costs CPU.
		DisableCompression: true,
	}
}

// New validates options and builds a client.
func New(o Options) (*Client, error) {
	if strings.TrimSpace(o.WorkerID) == "" {
		return nil, errors.New("orchestrator client: worker ID is required")
	}
	if !validHeaderValue(o.WorkerID) || !validHeaderValue(o.AuthToken) || !validHeaderValue(o.UserAgent) {
		return nil, errors.New("orchestrator client: worker ID, auth token and user agent must not contain control characters")
	}
	c := &Client{
		workerID:  o.WorkerID,
		userAgent: o.UserAgent,
		timeout:   o.Timeout,
		log:       o.Logger,
	}
	if c.userAgent == "" {
		c.userAgent = defaultUserAgent
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if o.AuthToken != "" {
		c.auth = "Bearer " + o.AuthToken
	}
	rt := o.Transport
	if rt == nil {
		rt = NewTransport()
	}
	c.hc = &http.Client{
		Transport: rt,
		// Never follow redirects: they would turn POSTs into GETs. A redirect
		// is surfaced as a StatusError (a configuration problem, retryable).
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	empty := ""
	c.base.Store(&empty)
	if o.BaseURL != "" {
		if err := c.SetBaseURL(o.BaseURL); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// BaseURL returns the current orchestrator base URL ("" if not known yet).
func (c *Client) BaseURL() string { return *c.base.Load() }

// SetBaseURL switches orchestrator (after mDNS rediscovery). Safe to call concurrently.
func (c *Client) SetBaseURL(u string) error {
	norm, err := normalizeBaseURL(u)
	if err != nil {
		return err
	}
	c.base.Store(&norm)
	return nil
}

func normalizeBaseURL(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return "", fmt.Errorf("orchestrator URL %q: %w", s, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("orchestrator URL %q: scheme must be http or https", s)
	}
	if u.Host == "" {
		return "", fmt.Errorf("orchestrator URL %q: missing host", s)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("orchestrator URL %q: must not have a query or fragment", s)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// Register declares the worker. An empty or non-JSON 2xx body is fine.
func (c *Client) Register(ctx context.Context, req protocol.RegisterRequest) (*protocol.RegisterResponse, error) {
	var resp protocol.RegisterResponse
	body, err := c.do(ctx, OpRegister, http.MethodPost, protocol.PathRegister, req, true)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		if jerr := json.Unmarshal(body, &resp); jerr != nil {
			// The response only carries optional hints; registration succeeded.
			c.log.Debug("ignoring unparsable register response", "error", jerr)
			resp = protocol.RegisterResponse{}
		}
	}
	return &resp, nil
}

// Sync is the heartbeat. Returns an error satisfying IsNotRegistered on 404.
// An empty 2xx body means {"ack": true} with no job.
func (c *Client) Sync(ctx context.Context, req protocol.SyncRequest) (*protocol.SyncResponse, error) {
	req.HardwareStats.CPUPercent = finite(req.HardwareStats.CPUPercent)
	req.HardwareStats.RAMPercent = finite(req.HardwareStats.RAMPercent)
	req.CurrentJobProgress = finite(req.CurrentJobProgress)
	body, err := c.do(ctx, OpSync, http.MethodPost, protocol.PathSync, req, true)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return &protocol.SyncResponse{Ack: true}, nil
	}
	var resp protocol.SyncResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		// Unlike register, a sync response may carry a job: we cannot just
		// ignore it. Retryable (the orchestrator reconciles lost assignments).
		return nil, &DecodeError{Op: OpSync, Err: err}
	}
	return &resp, nil
}

// UpdateJob sends progress. Returns an error satisfying IsJobGone on 409/410.
// The response body is ignored.
func (c *Client) UpdateJob(ctx context.Context, jobID string, req protocol.JobUpdateRequest) error {
	if err := protocol.ValidateJobID(jobID); err != nil {
		return &RequestError{Op: OpUpdate, Err: err}
	}
	req.Progress = finite(req.Progress)
	req.CurrentFPS = finite(req.CurrentFPS)
	req.Speed = finite(req.Speed)
	_, err := c.do(ctx, OpUpdate, http.MethodPatch, protocol.JobPath(jobID), req, false)
	return err
}

// Finalize reports a result. Callers use IsPermanent/IsRetryable to decide outbox handling.
// Any 2xx is an acknowledgement; the response body is ignored, so an odd body
// can never cause a delivered result to be sent again.
func (c *Client) Finalize(ctx context.Context, jobID string, req protocol.FinalizeRequest) error {
	if err := protocol.ValidateJobID(jobID); err != nil {
		return &RequestError{Op: OpFinalize, Err: err}
	}
	_, err := c.do(ctx, OpFinalize, http.MethodPost, protocol.FinalizePath(jobID), req, false)
	return err
}

// do performs one request. With wantBody it returns the (bounded, trimmed)
// 2xx body; otherwise the body is drained and discarded.
func (c *Client) do(ctx context.Context, op, method, path string, in any, wantBody bool) ([]byte, error) {
	base := c.BaseURL()
	if base == "" {
		return nil, fmt.Errorf("%s: %w", op, ErrNoBaseURL)
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, &RequestError{Op: op, Err: err}
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
	if err != nil {
		return nil, &RequestError{Op: op, Err: err}
	}
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	h.Set("User-Agent", c.userAgent)
	h.Set(protocol.HeaderWorkerID, c.workerID)
	h.Set(protocol.HeaderProtocolVersion, strconv.Itoa(protocol.Version))
	if c.auth != "" {
		h.Set("Authorization", c.auth)
	}

	start := time.Now()
	resp, err := c.hc.Do(req)
	if err != nil {
		c.debug(ctx, op, path, 0, start, err)
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer func() {
		// Drain (bounded) so the keep-alive connection can be reused.
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainBytes)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		serr := &StatusError{Op: op, Code: resp.StatusCode, Body: cleanBody(snippet)}
		c.debug(ctx, op, path, resp.StatusCode, start, nil)
		return nil, serr
	}
	c.debug(ctx, op, path, resp.StatusCode, start, nil)
	if !wantBody {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: read response: %w", op, err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("%s: %w (over %d bytes)", op, ErrResponseTooLarge, maxResponseBytes)
	}
	return bytes.TrimSpace(body), nil
}

func (c *Client) debug(ctx context.Context, op, path string, code int, start time.Time, err error) {
	if !c.log.Enabled(ctx, slog.LevelDebug) {
		return // keep the every-few-seconds sync allocation-free when not debugging
	}
	c.log.LogAttrs(ctx, slog.LevelDebug, "orchestrator request",
		slog.String("op", op), slog.String("path", path), slog.Int("status", code),
		slog.Duration("took", time.Since(start)), slog.Any("error", err))
}

// StatusError is a non-2xx answer.
type StatusError struct {
	Op   string // "register", "sync", "update", "finalize"
	Code int
	Body string // truncated to a few hundred bytes
}

func (e *StatusError) Error() string {
	msg := e.Op + ": HTTP " + strconv.Itoa(e.Code)
	if t := http.StatusText(e.Code); t != "" {
		msg += " " + t
	}
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// DecodeError means a 2xx response body could not be parsed. Retryable.
type DecodeError struct {
	Op  string
	Err error
}

func (e *DecodeError) Error() string { return e.Op + ": malformed response: " + e.Err.Error() }
func (e *DecodeError) Unwrap() error { return e.Err }

// RequestError means the request could not even be built (invalid job ID,
// unencodable payload). Permanent: sending it again cannot help.
type RequestError struct {
	Op  string
	Err error
}

func (e *RequestError) Error() string { return e.Op + ": invalid request: " + e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

func statusOf(err error) (*StatusError, bool) {
	var se *StatusError
	ok := errors.As(err, &se)
	return se, ok
}

// IsNotRegistered: the orchestrator does not know this worker (404 on sync) -> re-register.
// A 404 on a job endpoint is NOT "not registered".
func IsNotRegistered(err error) bool {
	se, ok := statusOf(err)
	return ok && se.Op == OpSync && se.Code == http.StatusNotFound
}

// IsJobGone: the job is no longer ours (409/410 on job endpoints) -> abort it.
func IsJobGone(err error) bool {
	se, ok := statusOf(err)
	return ok && (se.Op == OpUpdate || se.Op == OpFinalize) &&
		(se.Code == http.StatusConflict || se.Code == http.StatusGone)
}

// IsAuth: 401/403 -> misconfigured token. Retried slowly, logged loudly.
func IsAuth(err error) bool {
	se, ok := statusOf(err)
	return ok && (se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden)
}

// IsPermanent: the request will never succeed as-is (4xx other than 401/403/408/429),
// or it could not be built at all (RequestError).
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var re *RequestError
	if errors.As(err, &re) {
		return true
	}
	se, ok := statusOf(err)
	if !ok || se.Code < 400 || se.Code > 499 {
		return false
	}
	switch se.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return true
}

// IsRetryable: transport errors, timeouts, 5xx, 408, 429, 401/403 (and
// anything else that is not IsPermanent: redirects, malformed 2xx bodies,
// ErrNoBaseURL). Context cancellation is also retryable: the request was not
// rejected, the caller just stopped waiting (see IsCanceled to avoid logging
// it as a failure).
func IsRetryable(err error) bool { return err != nil && !IsPermanent(err) }

// IsCanceled reports whether err is due to the caller's context being
// canceled (typically shutdown). Not worth logging as a failure.
func IsCanceled(err error) bool { return errors.Is(err, context.Canceled) }

// IsTimeout reports whether err is a timeout (deadline exceeded or a network timeout).
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// finite replaces NaN/Inf (which encoding/json refuses) with 0 so a weird
// sensor reading can never stop the heartbeat.
func finite(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// cleanBody makes an error body safe to log on one line.
func cleanBody(b []byte) string {
	s := strings.ToValidUTF8(string(bytes.TrimSpace(b)), "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func validHeaderValue(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) < 0
}
