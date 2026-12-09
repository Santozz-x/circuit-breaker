package coingecko

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fake key for the tests only; it is not a real key.
const fakeKey = "CG-TEST-not-a-real-key"

type memRecorder struct {
	mu   sync.Mutex
	recs []CallRecord
	fail error
}

func (m *memRecorder) RecordCall(_ context.Context, r CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	m.recs = append(m.recs, r)
	return nil
}

type sleeps struct{ got []time.Duration }

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.got = append(s.got, d)
	return nil
}

func newTestClient(t *testing.T, h http.HandlerFunc, rec Recorder) (*Client, *sleeps, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sl := &sleeps{}
	c, err := New(Config{BaseURL: srv.URL, APIKey: fakeKey, Recorder: rec, Sleep: sl.sleep, Backoff: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return c, sl, srv
}

func TestDoesNotStartWithoutKey(t *testing.T) {
	if _, err := New(Config{APIKey: "  "}); !errors.Is(err, ErrMissingKey) {
		t.Fatalf("expected ErrMissingKey, got %v", err)
	}
}

func TestSendsKeyHeaderAndNeverPutsItInTheURL(t *testing.T) {
	var gotHeader, gotURL string
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(KeyHeader)
		gotURL = r.URL.String()
		fmt.Fprint(w, `{"gecko_says":"(V3) To the Moon!"}`)
	}, nil)
	if _, err := c.Get(context.Background(), "/ping", map[string]string{"b": "2", "a": "x y"}); err != nil {
		t.Fatal(err)
	}
	if gotHeader != fakeKey {
		t.Errorf("key header missing")
	}
	if strings.Contains(gotURL, fakeKey) {
		t.Errorf("key appeared in the URL: %s", gotURL)
	}
	if gotURL != "/ping?a=x+y&b=2" {
		t.Errorf("unexpected URL: %s", gotURL)
	}
}

func TestRawRecordHasTheBytesAndTheHash(t *testing.T) {
	body := `{"a": 1,  "b":"x"}` + "\n" // whitespace and a newline on purpose: nothing gets reformatted
	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }, rec)
	got, err := c.Get(context.Background(), "/simple/price", map[string]string{"ids": "solana"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	if !bytes.Equal(got.Body, []byte(body)) {
		t.Errorf("body altered: %q", got.Body)
	}
	if got.BodySHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("hash %s", got.BodySHA256)
	}
	if got.Status != 200 || got.Attempts != 1 || got.Endpoint != "/simple/price" || got.Params["ids"] != "solana" {
		t.Errorf("record: %+v", got)
	}
	if got.FetchedAt.Location() != time.UTC || got.FetchedAt.IsZero() {
		t.Errorf("FetchedAt must be UTC and set: %v", got.FetchedAt)
	}
	if len(rec.recs) != 1 || rec.recs[0].ID != got.ID || rec.recs[0].BodySHA256 != got.BodySHA256 {
		t.Errorf("recorder did not receive the record: %+v", rec.recs)
	}
	for k, v := range got.Params {
		if strings.Contains(k, "key") || strings.Contains(v, fakeKey) {
			t.Errorf("suspicious param: %s=%s", k, v)
		}
	}
}

func TestRetriesOn429HonoringRetryAfter(t *testing.T) {
	n := 0
	c, sl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			if n == 1 {
				w.Header().Set("Retry-After", "5")
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{}`)
	}, nil)
	rec, err := c.Get(context.Background(), "/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Attempts != 3 || c.Calls() != 3 {
		t.Errorf("attempts=%d calls=%d", rec.Attempts, c.Calls())
	}
	want := []time.Duration{5 * time.Second, 200 * time.Millisecond}
	if len(sl.got) != 2 || sl.got[0] != want[0] || sl.got[1] != want[1] {
		t.Errorf("waits %v, expected %v", sl.got, want)
	}
}

func TestGivesUpAfterTheAttemptsAndReturnsHTTPError(t *testing.T) {
	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "failure with %s in the body", fakeKey)
	}, rec)
	got, err := c.Get(context.Background(), "/ping", nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 503 || he.Attempts != 4 {
		t.Fatalf("error: %v", err)
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("key leaked into the error: %v", err)
	}
	if got == nil || len(rec.recs) != 1 || rec.recs[0].Status != 503 {
		t.Errorf("the failure response must be recorded too")
	}
	if c.Calls() != 4 {
		t.Errorf("calls=%d", c.Calls())
	}
}

func TestDoesNotRetryOn4xx(t *testing.T) {
	c, sl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, nil)
	_, err := c.Get(context.Background(), "/ping", nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 401 || he.Attempts != 1 || len(sl.got) != 0 || c.Calls() != 1 {
		t.Fatalf("err=%v waits=%v calls=%d", err, sl.got, c.Calls())
	}
}

type errTransport struct{}

func (errTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("connection failed using %s", fakeKey)
}

func TestNetworkFailureRetriesAndRedactsTheKey(t *testing.T) {
	sl := &sleeps{}
	c, err := New(Config{BaseURL: "http://127.0.0.1:9", APIKey: fakeKey, Sleep: sl.sleep, MaxRetries: 2,
		HTTPClient: &http.Client{Transport: errTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(context.Background(), "/ping", nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("key leaked into the network error: %v", err)
	}
	if c.Calls() != 3 {
		t.Errorf("calls=%d, expected 3", c.Calls())
	}
}

func TestRecorderFailureFailsTheCall(t *testing.T) {
	rec := &memRecorder{fail: errors.New("disk full")}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) }, rec)
	if _, err := c.Get(context.Background(), "/ping", nil); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("expected a recorder error, got %v", err)
	}
}

func TestCanceledContextStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { cancel(); w.WriteHeader(500) }, nil)
	if _, err := c.Get(ctx, "/ping", nil); err == nil {
		t.Fatal("expected an error")
	}
}

func TestEndpointMustStartWithSlash(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	if _, err := c.Get(context.Background(), "ping", nil); err == nil {
		t.Fatal("expected an error")
	}
}

// The key must never appear in a log, an error or the record. Here the output
// of the log package is captured during a successful flow and a failing one.
func TestKeyNeverAppearsInLogErrorOrRecord(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(500)
			fmt.Fprint(w, "error "+fakeKey)
			return
		}
		fmt.Fprint(w, `{}`)
	}, rec)
	var all strings.Builder
	if _, err := c.Get(context.Background(), "/ok", map[string]string{"x": "1"}); err != nil {
		all.WriteString(err.Error())
	}
	if _, err := c.Get(context.Background(), "/fail", nil); err != nil {
		all.WriteString(err.Error())
	}
	all.WriteString(logs.String())
	for _, r := range rec.recs {
		all.WriteString(fmt.Sprintf("%+v", r.Params))
		all.WriteString(r.Endpoint + r.ID)
	}
	if strings.Contains(all.String(), fakeKey) {
		t.Fatalf("key leaked")
	}
}

func TestInsecureBaseURLsAreRefused(t *testing.T) {
	bad := []string{
		"http://pro-api.coingecko.com/api/v3",          // no TLS
		"https://evil.example.com/api/v3",              // unknown host
		"https://pro-api.coingecko.com.evil.io/api/v3", // deceptive suffix
		"https://user:pw@pro-api.coingecko.com/api/v3", // credentials in the URL // secrets-scan:allow
		"https://pro-api.coingecko.com/api/v3?k=1",     // query
		"ftp://pro-api.coingecko.com/",                 // scheme
		"pro-api.coingecko.com/api/v3",                 // no scheme
	}
	for _, u := range bad {
		if _, err := New(Config{BaseURL: u, APIKey: fakeKey}); !errors.Is(err, ErrBadBaseURL) {
			t.Errorf("%q should be refused, got %v", u, err)
		}
	}
	for _, u := range []string{"", "https://pro-api.coingecko.com/api/v3", "http://127.0.0.1:9/x", "http://localhost:1"} {
		if _, err := New(Config{BaseURL: u, APIKey: fakeKey}); err != nil {
			t.Errorf("%q should pass: %v", u, err)
		}
	}
}

// Go forwards custom headers on a redirect to another host; that is why the
// client refuses any redirect and the key never reaches the destination.
func TestDoesNotFollowRedirectAndDoesNotLeakTheKey(t *testing.T) {
	var leaked bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(KeyHeader) != "" {
			leaked = true
		}
	}))
	defer target.Close()
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/theft", http.StatusFound)
	}, nil)
	_, err := c.Get(context.Background(), "/ping", nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if leaked {
		t.Fatal("the key reached the redirect host")
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Fatal("key in the error")
	}
}
