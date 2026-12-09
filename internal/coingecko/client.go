// Package coingecko is the Coingecko REST client and the raw record of every
// call. Everything the rest of the system knows about prices comes from here,
// and every response is stored byte for byte with its SHA-256.
package coingecko

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// KeyHeader is the authentication header of the Pro/Analyst plan.
	KeyHeader = "x-cg-pro-api-key"

	defaultBaseURL    = "https://pro-api.coingecko.com/api/v3"
	defaultMaxRetries = 3
	defaultBackoff    = 500 * time.Millisecond
	maxBackoff        = 8 * time.Second
	maxBodyBytes      = 8 << 20
)

// ErrMissingKey: the client does not start without a key.
var ErrMissingKey = errors.New("coingecko: API key missing")

// ErrBadBaseURL: the base URL is not a safe destination for the key.
var ErrBadBaseURL = errors.New("coingecko: BaseURL rejected")

// ErrRedirect: the server tried to redirect; the client never follows
// redirects, because the key header would go along to the destination.
var ErrRedirect = errors.New("coingecko: redirect refused")

// allowedHosts are the only remote hosts that receive the key.
var allowedHosts = map[string]bool{"pro-api.coingecko.com": true}

// checkBaseURL only accepts https for a listed host; http only on loopback
// (local tests). It refuses user/password, query and fragment in the URL, so
// the key never travels or gets logged inside it.
func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: invalid URL", ErrBadBaseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: no credentials, query or fragment allowed in the URL", ErrBadBaseURL)
	}
	host := u.Hostname()
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	switch {
	case loopback && (u.Scheme == "http" || u.Scheme == "https"):
		return nil
	case u.Scheme == "https" && allowedHosts[host]:
		return nil
	}
	return fmt.Errorf("%w: https only, for known Coingecko hosts (or loopback in tests)", ErrBadBaseURL)
}

// HTTPError is returned when the final response is not 2xx. It never carries
// the key: only the status, the endpoint and a snippet of the body.
type HTTPError struct {
	Endpoint string
	Status   int
	Attempts int
	Snippet  string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("coingecko: %s answered HTTP %d after %d attempt(s): %s", e.Endpoint, e.Status, e.Attempts, e.Snippet)
}

// CallRecord is the raw record of a call (T1.2). Body is the exact bytes
// received; BodySHA256 is their hash. Params does not include the key.
type CallRecord struct {
	ID         string
	Endpoint   string
	Params     map[string]string
	FetchedAt  time.Time
	Status     int
	Attempts   int
	Body       []byte
	BodySHA256 string
	DurationMs int64
}

// Recorder receives every completed call (including those that failed with an
// HTTP response). If it returns an error the whole call fails: data without a
// record cannot be used as evidence.
type Recorder interface {
	RecordCall(ctx context.Context, rec CallRecord) error
}

// Config configures the Client. Now and Sleep exist for the tests.
type Config struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	MaxRetries int
	Backoff    time.Duration
	Recorder   Recorder
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error
}

// Client is safe for concurrent use.
type Client struct {
	cfg   Config
	calls atomic.Int64 // HTTP calls sent (includes retried attempts)
	seq   atomic.Int64
}

// New validates the configuration and returns the client.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, ErrMissingKey
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if err := checkBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	} else {
		hc := *cfg.HTTPClient // copy: do not touch the caller's client
		cfg.HTTPClient = &hc
	}
	cfg.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirect }
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	} else if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaultMaxRetries
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = defaultBackoff
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	return &Client{cfg: cfg}, nil
}

// Calls returns how many HTTP requests the client has sent so far (every
// attempt counts, because that is how the key quota counts).
func (c *Client) Calls() int64 { return c.calls.Load() }

// Get calls an endpoint (e.g. "/ping") with the given parameters and returns
// the raw record. On 429 and 5xx it retries with exponential backoff, honoring
// Retry-After. On any other non-2xx status it returns *HTTPError, but the
// record is also stored and returned.
func (c *Client) Get(ctx context.Context, endpoint string, params map[string]string) (*CallRecord, error) {
	if !strings.HasPrefix(endpoint, "/") {
		return nil, fmt.Errorf("coingecko: endpoint must start with /: %q", endpoint)
	}
	full := c.cfg.BaseURL + endpoint
	if q := encodeParams(params); q != "" {
		full += "?" + q
	}

	start := c.cfg.Now()
	rec := &CallRecord{
		ID:       fmt.Sprintf("cg_%d_%04d", start.UTC().UnixMilli(), c.seq.Add(1)),
		Endpoint: endpoint,
		Params:   copyParams(params),
	}

	var lastErr error
	for attempt := 1; attempt <= 1+c.cfg.MaxRetries; attempt++ {
		rec.Attempts = attempt
		body, status, retryAfter, err := c.do(ctx, full)
		if err != nil {
			lastErr = c.redact(err)
			if ctx.Err() != nil {
				return nil, lastErr
			}
			if attempt > c.cfg.MaxRetries {
				return nil, lastErr
			}
			if serr := c.cfg.Sleep(ctx, c.delay(attempt, 0)); serr != nil {
				return nil, serr
			}
			continue
		}
		rec.Status = status
		rec.Body = body
		if (status == http.StatusTooManyRequests || status >= 500) && attempt <= c.cfg.MaxRetries {
			if serr := c.cfg.Sleep(ctx, c.delay(attempt, retryAfter)); serr != nil {
				return nil, serr
			}
			continue
		}
		lastErr = nil
		break
	}
	if rec.Body == nil && lastErr != nil {
		return nil, lastErr
	}

	sum := sha256.Sum256(rec.Body)
	rec.BodySHA256 = hex.EncodeToString(sum[:])
	rec.FetchedAt = c.cfg.Now().UTC()
	rec.DurationMs = rec.FetchedAt.Sub(start.UTC()).Milliseconds()

	if c.cfg.Recorder != nil {
		if err := c.cfg.Recorder.RecordCall(ctx, *rec); err != nil {
			return rec, fmt.Errorf("coingecko: recording call %s: %w", rec.ID, err)
		}
	}
	if rec.Status < 200 || rec.Status > 299 {
		return rec, &HTTPError{Endpoint: endpoint, Status: rec.Status, Attempts: rec.Attempts, Snippet: c.snippet(rec.Body)}
	}
	return rec, nil
}

func (c *Client) do(ctx context.Context, full string) (body []byte, status int, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set(KeyHeader, c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	c.calls.Add(1)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, 0, 0, err
	}
	if len(body) > maxBodyBytes {
		return nil, 0, 0, fmt.Errorf("coingecko: response above %d bytes", maxBodyBytes)
	}
	if body == nil {
		body = []byte{}
	}
	return body, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After"), c.cfg.Now()), nil
}

func (c *Client) delay(attempt int, retryAfter time.Duration) time.Duration {
	d := c.cfg.Backoff << (attempt - 1)
	if d > maxBackoff || d <= 0 {
		d = maxBackoff
	}
	if retryAfter > d {
		d = retryAfter
	}
	return d
}

// redact strips the key from any error (net/http includes the URL, not the
// header, but it costs nothing to be sure).
func (c *Client) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, c.cfg.APIKey) {
		return errors.New(strings.ReplaceAll(msg, c.cfg.APIKey, "[key-removed]"))
	}
	return err
}

func (c *Client) snippet(b []byte) string {
	s := strings.ReplaceAll(string(b), c.cfg.APIKey, "[key-removed]")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func encodeParams(p map[string]string) string {
	if len(p) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(url.QueryEscape(k))
		sb.WriteByte('=')
		sb.WriteString(url.QueryEscape(p[k]))
	}
	return sb.String()
}

func copyParams(p map[string]string) map[string]string {
	out := make(map[string]string, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ErrBodyHashMismatch: the stored body does not match the recorded SHA-256.
var ErrBodyHashMismatch = errors.New("coingecko: raw body hash does not match")

// VerifyBody checks that Body still has the hash recorded in BodySHA256.
func (c *CallRecord) VerifyBody() error {
	sum := sha256.Sum256(c.Body)
	if hex.EncodeToString(sum[:]) != c.BodySHA256 {
		return ErrBodyHashMismatch
	}
	return nil
}
