package gemini

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeKey = "AQ.TEST-not-a-real-key-0123456789abcdef" // secrets-scan:allow

func okBody(text string) string {
	b, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{
		"finishReason": "STOP", "content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}}}})
	return string(b)
}

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	c, err := New(fakeKey, "", WithBaseURL(s.URL))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func reply(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func TestRequestShapeAndKeyPlacement(t *testing.T) {
	var gotPath, gotQuery, gotKey string
	var gotBody map[string]any
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotKey = r.URL.Path, r.URL.RawQuery, r.Header.Get("x-goog-api-key")
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("method/content type: %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		json.NewDecoder(r.Body).Decode(&gotBody)
		io.WriteString(w, okBody(`{"verdict":"NO_OBJECTION"}`))
	})
	out, err := c.Complete(context.Background(), "SYS", "USER")
	if err != nil || out != `{"verdict":"NO_OBJECTION"}` {
		t.Fatalf("%q %v", out, err)
	}
	if gotPath != "/models/"+DefaultModel+":generateContent" || gotQuery != "" {
		t.Errorf("the key must not be in the URL: %s ? %s", gotPath, gotQuery)
	}
	if gotKey != fakeKey {
		t.Error("key header missing")
	}
	enc, _ := json.Marshal(gotBody)
	for _, want := range []string{`"systemInstruction":{"parts":[{"text":"SYS"}]}`, `"parts":[{"text":"USER"}],"role":"user"`,
		`"temperature":0`, `"responseMimeType":"application/json"`, `"maxOutputTokens":1024`} {
		if !strings.Contains(string(enc), want) {
			t.Errorf("body without %s: %s", want, enc)
		}
	}
	if strings.Contains(string(enc), fakeKey) {
		t.Error("the key must not be in the body")
	}
	if c.Name() != "gemini:"+DefaultModel {
		t.Errorf("name %q", c.Name())
	}
}

// INJECTED FAILURE: every way the provider can answer badly is an error.
func TestEveryBadAnswerIsAnError(t *testing.T) {
	cases := map[string]struct {
		code int
		body string
	}{
		"rate limited":           {429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota"}}`},
		"overloaded":             {503, `{"error":{"code":503,"status":"UNAVAILABLE","message":"high demand"}}`},
		"server error, no JSON":  {500, `<html>oops</html>`},
		"model gone":             {404, `{"error":{"code":404,"status":"NOT_FOUND","message":"no longer available"}}`},
		"not JSON on 200":        {200, `hello`},
		"no candidates":          {200, `{"candidates":[]}`},
		"empty object":           {200, `{}`},
		"candidate without text": {200, `{"candidates":[{"finishReason":"STOP","content":{"role":"model"}}]}`},
		"blank text":             {200, okBody("  \n")},
		"cut by the token limit": {200, `{"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"{\"verdict\":"}]}}]}`},
		"safety":                 {200, `{"candidates":[{"finishReason":"SAFETY"}]}`},
		"prompt blocked":         {200, `{"promptFeedback":{"blockReason":"OTHER"}}`},
		"only thoughts":          {200, `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"thinking","thought":true}]}}]}`},
	}
	for name, cs := range cases {
		c := serve(t, reply(cs.code, cs.body))
		if out, err := c.Complete(context.Background(), "s", "u"); err == nil || out != "" {
			t.Errorf("%s: got %q, %v", name, out, err)
		}
	}
}

func TestRetryOnlyOnOverloadAndOnlyOnce(t *testing.T) {
	cases := []struct {
		name  string
		codes []int // answer per attempt; the last repeats
		calls int64
		ok    bool
	}{
		{"503 then OK", []int{503, 200}, 2, true},
		{"429 then OK", []int{429, 200}, 2, true},
		{"503 twice", []int{503}, 2, false},
		{"400 is final", []int{400, 200}, 1, false},
		{"500 is final", []int{500, 200}, 1, false},
		{"404 is final", []int{404, 200}, 1, false},
		{"OK first", []int{200}, 1, true},
	}
	for _, cs := range cases {
		var n atomic.Int64
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			i := int(n.Add(1)) - 1
			if i >= len(cs.codes) {
				i = len(cs.codes) - 1
			}
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"USER"`) {
				t.Errorf("%s: attempt %d lost the body: %q", cs.name, i+1, b)
			}
			if cs.codes[i] == 200 {
				io.WriteString(w, okBody(`{"verdict":"NO_OBJECTION"}`))
				return
			}
			w.WriteHeader(cs.codes[i])
			io.WriteString(w, `{"error":{"status":"X","message":"m"}}`)
		})
		_, err := c.Complete(context.Background(), "s", "USER")
		if (err == nil) != cs.ok || n.Load() != cs.calls {
			t.Errorf("%s: err=%v calls=%d (want ok=%v calls=%d)", cs.name, err, n.Load(), cs.ok, cs.calls)
		}
	}
}

func TestRetryStopsWhenTheContextEnds(t *testing.T) {
	var n atomic.Int64
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) { n.Add(1); w.WriteHeader(503) })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Complete(ctx, "s", "u"); err == nil || n.Load() != 1 {
		t.Errorf("err=%v calls=%d", err, n.Load())
	}
}

func TestThoughtPartsAreDropped(t *testing.T) {
	body := `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"reasoning...","thought":true},{"text":"{\"verdict\":"},{"text":"\"BLOCK\"}"}]}}]}`
	c := serve(t, reply(200, body))
	out, err := c.Complete(context.Background(), "s", "u")
	if err != nil || out != `{"verdict":"BLOCK"}` {
		t.Errorf("%q %v", out, err)
	}
}

// A hostile or buggy server that echoes the key must not get it into an error.
func TestErrorsNeverCarryTheKey(t *testing.T) {
	echo := `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"API key ` + fakeKey + ` is not valid"}}`
	c := serve(t, reply(400, echo))
	_, err := c.Complete(context.Background(), "s", "u")
	if err == nil || strings.Contains(err.Error(), fakeKey) || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("%v", err)
	}
	// The same for a finish reason and for a long message.
	c = serve(t, reply(200, `{"candidates":[{"finishReason":"`+fakeKey+`"}]}`))
	if _, err := c.Complete(context.Background(), "s", "u"); err == nil || strings.Contains(err.Error(), fakeKey) {
		t.Errorf("%v", err)
	}
	long := `{"error":{"message":"` + strings.Repeat("x", 5000) + `"}}`
	c = serve(t, reply(500, long))
	if _, err := c.Complete(context.Background(), "s", "u"); err == nil || len(err.Error()) > 300 {
		t.Errorf("error not bounded: %v", err)
	}
}

func TestRedirectsAreNotFollowedSoTheKeyStaysHome(t *testing.T) {
	var hits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("x-goog-api-key") != "" {
			t.Error("the key reached another host")
		}
		io.WriteString(w, okBody(`{"verdict":"NO_OBJECTION"}`))
	}))
	defer other.Close()
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	})
	if _, err := c.Complete(context.Background(), "s", "u"); err == nil {
		t.Error("a redirect is not an answer")
	}
	if hits.Load() != 0 {
		t.Errorf("the redirect was followed %d time(s)", hits.Load())
	}
}

func TestOversizedResponseIsRefused(t *testing.T) {
	c := serve(t, reply(200, okBody(strings.Repeat("a", maxResponseBytes))))
	if _, err := c.Complete(context.Background(), "s", "u"); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Errorf("%v", err)
	}
}

func TestContextCancelsTheCall(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Complete(ctx, "s", "u"); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

func TestNetworkErrorHidesTheURL(t *testing.T) {
	s := httptest.NewServer(nil)
	base := s.URL
	s.Close() // nothing listens any more
	c, _ := New(fakeKey, "", WithBaseURL(base))
	_, err := c.Complete(context.Background(), "s", "u")
	if err == nil || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), fakeKey) {
		t.Errorf("%v", err)
	}
}

func TestNewValidation(t *testing.T) {
	bad := map[string][3]string{
		"no key":          {"", "", ""},
		"blank key":       {"   ", "", ""},
		"key with space":  {"AQ.a b", "", ""},
		"key with quote":  {`AQ."x`, "", ""},
		"model with path": {fakeKey, "../v1/other", ""},
		"model with ?":    {fakeKey, "m?key=1", ""},
		"model uppercase": {fakeKey, "Gemini", ""},
		"model too long":  {fakeKey, strings.Repeat("a", 65), ""},
		"http remote":     {fakeKey, "", "http://example.com"},
		"ftp":             {fakeKey, "", "ftp://127.0.0.1"},
		"credential URL":  {fakeKey, "", "https://user:pw@example.com"}, // secrets-scan:allow
		"query in URL":    {fakeKey, "", "https://example.com/?key=abc"},
		"no host":         {fakeKey, "", "https://"},
	}
	for name, a := range bad {
		var opts []Option
		if a[2] != "" {
			opts = append(opts, WithBaseURL(a[2]))
		}
		if _, err := New(a[0], a[1], opts...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, base := range []string{"https://example.com/v1", "http://127.0.0.1:9", "http://[::1]:9"} {
		if _, err := New(fakeKey, "gemini-3.5-flash", WithBaseURL(base)); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	c, _ := New(" "+fakeKey+"\n", "")
	if c.base != Endpoint || c.key != fakeKey || c.model != DefaultModel {
		t.Errorf("defaults: %+v", c)
	}
}
