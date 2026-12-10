package market

import (
	"errors"
	"fmt"
	"testing"

	"circuitbreaker/internal/coingecko"
)

func TestParsePool(t *testing.T) {
	const pool, mint = "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE", "So11111111111111111111111111111111111111112"
	body := func(address, base, price string) *coingecko.CallRecord {
		return &coingecko.CallRecord{ID: "cg_1", Status: 200, Body: []byte(fmt.Sprintf(
			`{"data":{"attributes":{"address":%q,"base_token_price_usd":%q},"relationships":{"base_token":{"data":{"id":"solana_%s"}}}}}`, address, price, base))}
	}
	q, err := ParsePool(body(pool, mint, "61.20"), pool, mint)
	if err != nil || q.PriceUSD != "61.20" || q.Source != SourcePool || q.Pool != pool || q.CallID != "cg_1" || q.SourceTime != nil {
		t.Fatalf("%+v %v", q, err)
	}
	failed := body(pool, mint, "61")
	failed.Status = 500
	for name, rec := range map[string]*coingecko.CallRecord{
		"another pool":  body("11111111111111111111111111111112", mint, "61"),
		"another token": body(pool, "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", "61"),
		"no price":      body(pool, mint, ""),
		"zero price":    body(pool, mint, "0"),
		"negative":      body(pool, mint, "-1"),
		"error status":  failed,
		"not JSON":      {Status: 200, Body: []byte("<html>")},
	} {
		if _, err := ParsePool(rec, pool, mint); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
