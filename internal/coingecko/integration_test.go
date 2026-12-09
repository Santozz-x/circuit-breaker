//go:build integration

package coingecko_test

import (
	"context"
	"os"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/store"
)

// Real Coingecko call (1 request, /ping). Run with:
//
//	make test-integration
//
// The key comes from the environment (COINGECKO_API_KEY); the Makefile reads
// it from .env without printing it.
func TestRealPing(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY not set")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key, Recorder: st})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec, err := c.Get(ctx, "/ping", nil)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if rec.Status != 200 || rec.BodySHA256 == "" || len(rec.Body) == 0 {
		t.Fatalf("unexpected record: status=%d bytes=%d", rec.Status, len(rec.Body))
	}
	back, err := st.GetCall(ctx, rec.ID)
	if err != nil || back.BodySHA256 != rec.BodySHA256 {
		t.Fatalf("record did not come back from the database: %v", err)
	}
	t.Logf("HTTP %d, %d bytes, sha256=%s, %d ms, attempts=%d, HTTP calls=%d",
		rec.Status, len(rec.Body), rec.BodySHA256, rec.DurationMs, rec.Attempts, c.Calls())
}
