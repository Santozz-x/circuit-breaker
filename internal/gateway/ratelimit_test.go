package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLimiterBucket(t *testing.T) {
	l := newLimiter(6) // 1 token every 10 s, bucket of 6
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		if ok, _ := l.allow("a", t0); !ok {
			t.Fatalf("token %d should pass", i)
		}
	}
	ok, wait := l.allow("a", t0)
	if ok || wait != 10*time.Second {
		t.Fatalf("7th request: ok=%v wait=%v, expected refusal and 10s", ok, wait)
	}
	if ok, _ := l.allow("b", t0); !ok {
		t.Error("another agent cannot be affected")
	}
	if ok, _ := l.allow("a", t0.Add(9*time.Second)); ok {
		t.Error("at 9 s there is still no token")
	}
	if ok, _ := l.allow("a", t0.Add(10*time.Second)); !ok {
		t.Error("at 10 s there is a token")
	}
	// A long time later the bucket goes back to the ceiling and does not accumulate beyond it.
	later := t0.Add(24 * time.Hour)
	n := 0
	for ; n < 100; n++ {
		if ok, _ := l.allow("a", later); !ok {
			break
		}
	}
	if n != 6 {
		t.Errorf("a full bucket should give 6 tokens, gave %d", n)
	}
}

func TestLimiterDefaultWhenZero(t *testing.T) {
	l := newLimiter(0)
	n := 0
	for ; n < 1000; n++ {
		if ok, _ := l.allow("a", time.Unix(0, 0)); !ok {
			break
		}
	}
	if n != DefaultRatePerMinute {
		t.Errorf("default %d, expected %d", n, DefaultRatePerMinute)
	}
}

func TestRateLimitHTTP(t *testing.T) {
	e := newEnv(t)
	e.h.limit = newLimiter(5)
	for i := 0; i < 5; i++ {
		if r := e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "10000000", destA)); r.code != 200 {
			t.Fatalf("request %d: %d %s", i, r.code, r.raw)
		}
	}
	r := e.post(t, e.tokA, reqBody("req-00000009", "10000000", destA))
	if r.code != 429 || r.body["error"] != "rate_limited" {
		t.Fatalf("expected 429: %d %s", r.code, r.raw)
	}
	// Retry-After present and numeric.
	rr := e.postRaw(t, e.tokA, reqBody("req-00000009", "10000000", destA))
	if got := rr.Header().Get("Retry-After"); got == "" || strings.Trim(got, "0123456789") != "" {
		t.Errorf("Retry-After %q", got)
	}
	// The refused request did not call Coingecko nor store anything.
	if _, err := e.st.GetEvidence(t.Context(), "dec_agent-a_req-00000009"); err == nil {
		t.Error("a rate-limited request cannot become a decision")
	}
	// Another agent proceeds normally; a wrong token is still 401 and spends nobody's token.
	if r := e.post(t, e.tokB, reqBody("req-00000001", "10000000", destA)); r.code != 200 {
		t.Errorf("agent-b: %d %s", r.code, r.raw)
	}
	if r := e.post(t, "cbt_"+strings.Repeat("0", 64), reqBody("req-00000001", "1", destA)); r.code != 401 {
		t.Errorf("wrong token: %d", r.code)
	}
	// After a minute agent-a is back.
	e.clk.Add(time.Minute)
	if r := e.post(t, e.tokA, reqBody("req-0000000a", "10000000", destA)); r.code != 200 {
		t.Errorf("after 1 min: %d %s", r.code, r.raw)
	}
}
