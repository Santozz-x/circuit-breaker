//go:build integration

package market

import (
	"context"
	"math/big"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
)

// Calibration of the auditor tolerance (T6.1): measures the real divergence
// between the /simple price and the onchain price of the same mint, over
// several spaced samples. Each sample spends 2 calls. It asserts nothing about
// the result: it records the numbers so the tolerance comes from data, not from
// a guess.
//
//	CB_CALIBRATE_SAMPLES (default 15) and CB_CALIBRATE_GAP_SECONDS (default 20)
func TestCalibrateDivergenceBetweenSources(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY not set")
	}
	n := envInt("CB_CALIBRATE_SAMPLES", 15)
	gap := time.Duration(envInt("CB_CALIBRATE_GAP_SECONDS", 20)) * time.Second
	c, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry("../../config/assets.example.json")
	if err != nil {
		t.Fatal(err)
	}
	sol, err := reg.BySymbol("SOL")
	if err != nil {
		t.Fatal(err)
	}

	var bps []float64
	start := time.Now()
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		qs, err1 := SimplePrice(ctx, c, sol)
		qo, err2 := OnchainPrice(ctx, c, sol)
		cancel()
		if err1 != nil || err2 != nil {
			t.Logf("sample %d: failure simple=%v onchain=%v", i+1, err1 != nil, err2 != nil)
		} else {
			a, _ := new(big.Rat).SetString(qs.PriceUSD)
			b, _ := new(big.Rat).SetString(qo.PriceUSD)
			d := new(big.Rat).Sub(a, b)
			d.Abs(d)
			d.Quo(d, a)
			d.Mul(d, big.NewRat(10000, 1))
			f, _ := d.Float64()
			bps = append(bps, f)
			t.Logf("sample %d: simple=%s onchain=%s divergence=%.2f bps", i+1, qs.PriceUSD, qo.PriceUSD, f)
		}
		if i < n-1 {
			time.Sleep(gap)
		}
	}
	if len(bps) == 0 {
		t.Fatal("no valid sample")
	}
	sort.Float64s(bps)
	t.Logf("SUMMARY: %d of %d valid samples in %s; min=%.2f median=%.2f p90=%.2f max=%.2f bps; HTTP calls=%d",
		len(bps), n, time.Since(start).Round(time.Second), bps[0], bps[len(bps)/2], bps[(len(bps)*9)/10], bps[len(bps)-1], c.Calls())
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}
