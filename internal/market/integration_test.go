//go:build integration

package market

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
)

// Real Coingecko calls (4 requests). Run with `make test-integration`.
func TestRealMarket(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY not set")
	}
	c, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	reg, err := LoadRegistry("../../config/assets.example.json")
	if err != nil {
		t.Fatal(err)
	}
	sol, err := reg.BySymbol("SOL")
	if err != nil {
		t.Fatal(err)
	}

	qs, err := SimplePrice(ctx, c, sol)
	if err != nil {
		t.Fatalf("simple: %v", err)
	}
	qo, err := OnchainPrice(ctx, c, sol)
	if err != nil {
		t.Fatalf("onchain: %v", err)
	}
	if v := (Freshness{MaxAge: 10 * time.Minute, MaxFutureSkew: 30 * time.Second}).Check(qs, time.Now()); v != nil {
		t.Errorf("the /simple price should be fresh: %v", v)
	}
	if qo.SourceTime != nil {
		t.Errorf("onchain started reporting a timestamp; revisit T1.5: %v", qo.SourceTime)
	}
	ps, _ := new(big.Rat).SetString(qs.PriceUSD)
	po, _ := new(big.Rat).SetString(qo.PriceUSD)
	diff := new(big.Rat).Sub(ps, po)
	diff.Abs(diff).Quo(diff, ps)
	pct, _ := diff.Float64()
	t.Logf("SOL simple=%s onchain=%s divergence=%.2f%% age(simple)=%s",
		qs.PriceUSD, qo.PriceUSD, pct*100, time.Since(*qs.SourceTime).Round(time.Second))

	// A real nonexistent mint: the API answers 200 empty and the system must become NO_COVERAGE.
	fake := Asset{Symbol: "FAKE", MainnetMint: "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr", Decimals: 6}
	if _, err := SimplePrice(ctx, c, fake); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("simple with nonexistent mint: %v", err)
	}
	if _, err := OnchainPrice(ctx, c, fake); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("onchain with nonexistent mint: %v", err)
	}
	t.Logf("HTTP calls spent: %d", c.Calls())
}
