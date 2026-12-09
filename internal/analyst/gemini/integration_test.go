//go:build integration

package gemini_test

import (
	"context"
	"os"
	"testing"
	"time"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/analyst/gemini"
)

// Real call to the provider: GEMINI_API_KEY (and optionally GEMINI_MODEL) from
// the environment. It prints status, verdict and latency, never the key.
func TestRealReview(t *testing.T) {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	m, err := gemini.New(key, os.Getenv("GEMINI_MODEL"))
	if err != nil {
		t.Fatal(err)
	}
	facts := []analyst.Fact{
		{ID: "intent", Field: "asset", Value: "SOL"},
		{ID: "intent", Field: "amount_base_units", Value: "500000000"},
		{ID: "intent", Field: "destination", Value: "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"},
		{ID: "cg_0001", Field: "price_usd", Value: "59.97"},
		{ID: "cg_0001", Field: "source_time", Value: "2026-12-09T12:00:03.000Z"},
		{ID: "valuation", Field: "value_usd", Value: "29.985000"},
		{ID: "audit", Field: "divergence_bps", Value: "24.10"},
		{ID: "audit", Field: "tolerance_bps", Value: "150"},
	}
	for i := 0; i < 3; i++ {
		start := time.Now()
		o := (&analyst.Analyst{Model: m}).Review(context.Background(), facts)
		t.Logf("run %d: model=%s status=%s verdict=%s latency=%s err=%v", i+1, o.Model, o.Status, o.Verdict, time.Since(start).Round(time.Millisecond), o.Err)
		if o.Status != analyst.StatusOK {
			t.Logf("  output: %.300s", o.Output)
		}
	}
}
