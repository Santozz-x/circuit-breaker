package market

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
)

const (
	wSOL       = "So11111111111111111111111111111111111111112"
	usdcMain   = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	devnetTest = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr" // any valid test mint
	nonexist   = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr"
)

func replay(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rec(body string) *coingecko.CallRecord {
	return &coingecko.CallRecord{ID: "cg_test", Status: 200, Body: []byte(body),
		FetchedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
}

// ---------- base58 ----------

func TestBase58(t *testing.T) {
	for _, ok := range []string{wSOL, usdcMain, "11111111111111111111111111111111"} {
		if !validPubkey(ok) {
			t.Errorf("%s should be valid", ok)
		}
	}
	for _, bad := range []string{"", "0OIl", wSOL + "1", wSOL[:40], "abc", wSOL[:43] + "0"} {
		if validPubkey(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

// ---------- registry ----------

const cfgOK = `{"schema_version":1,"assets":[
 {"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9},
 {"symbol":"USDC","native":false,"devnet_mint":"` + devnetTest + `","mainnet_mint":"` + usdcMain + `","decimals":6}]}`

func TestRegistryExampleLoads(t *testing.T) {
	r, err := LoadRegistry("../../config/assets.example.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.BySymbol("SOL")
	if err != nil || !a.Native || a.MainnetMint != wSOL || a.Decimals != 9 {
		t.Fatalf("SOL: %+v %v", a, err)
	}
}

func TestRegistryResolve(t *testing.T) {
	r, err := ParseRegistry([]byte(cfgOK))
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.ByDevnetMint(devnetTest)
	if err != nil || a.Symbol != "USDC" || a.MainnetMint != usdcMain {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := r.BySymbol("DOGE"); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("symbol outside: %v", err)
	}
	if _, err := r.ByDevnetMint(wSOL); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("mint outside: %v", err)
	}
}

func TestRegistryHashChangesWithConfig(t *testing.T) {
	a, _ := ParseRegistry([]byte(cfgOK))
	b, _ := ParseRegistry([]byte(strings.Replace(cfgOK, `"decimals":6`, `"decimals":7`, 1)))
	again, _ := ParseRegistry([]byte(cfgOK))
	if a.Hash() == b.Hash() {
		t.Error("hash did not change with decimals")
	}
	if a.Hash() != again.Hash() || len(a.Hash()) != 64 {
		t.Error("hash is not stable")
	}
}

func TestRegistryRefusesBadConfig(t *testing.T) {
	sol := `{"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9}`
	cases := map[string]string{
		"empty":                `{"schema_version":1,"assets":[]}`,
		"version":              `{"schema_version":2,"assets":[` + sol + `]}`,
		"extra field":          `{"schema_version":1,"extra":1,"assets":[` + sol + `]}`,
		"extra asset field":    `{"schema_version":1,"assets":[{"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9,"x":1}]}`,
		"lowercase symbol":     strings.Replace(cfgOK, `"symbol":"SOL"`, `"symbol":"sol"`, 1),
		"repeated symbol":      `{"schema_version":1,"assets":[` + sol + `,` + sol + `]}`,
		"invalid main mint":    strings.Replace(cfgOK, wSOL, "notbase58!", 1),
		"native with devnet":   strings.Replace(cfgOK, `"native":true,"devnet_mint":""`, `"native":true,"devnet_mint":"`+devnetTest+`"`, 1),
		"token without devnet": strings.Replace(cfgOK, `"devnet_mint":"`+devnetTest+`"`, `"devnet_mint":""`, 1),
		"decimals too high":    strings.Replace(cfgOK, `"decimals":9`, `"decimals":19`, 1),
		"repeated main":        strings.Replace(cfgOK, usdcMain, wSOL, 1),
		"broken json":          `{`,
	}
	for name, c := range cases {
		if _, err := ParseRegistry([]byte(c)); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: expected ErrConfig, got %v", name, err)
		}
	}
}

// ---------- price parsing (real REPLAY responses) ----------

func TestParseSimpleReplay(t *testing.T) {
	r := rec(string(replay(t, "replay_simple_token_price_2026-12-08.json")))
	q, err := ParseSimple(r, wSOL)
	if err != nil {
		t.Fatal(err)
	}
	if q.PriceUSD != "59.97" || q.Source != SourceSimple || q.CallID != "cg_test" || q.ObservedAt != r.FetchedAt {
		t.Errorf("quote: %+v", q)
	}
	if q.SourceTime == nil || q.SourceTime.Unix() != 1796734503 || q.SourceTime.Location() != time.UTC {
		t.Errorf("SourceTime: %v", q.SourceTime)
	}
	u, err := ParseSimple(r, usdcMain)
	if err != nil || u.PriceUSD != "0.999872" {
		t.Errorf("USDC: %+v %v", u, err)
	}
}

func TestParseOnchainReplay(t *testing.T) {
	q, err := ParseOnchain(rec(string(replay(t, "replay_onchain_token_price_2026-12-08.json"))), wSOL)
	if err != nil {
		t.Fatal(err)
	}
	if q.PriceUSD != "60.488109884458140768923227499" || q.Source != SourceOnchain {
		t.Errorf("quote: %+v", q)
	}
	if q.SourceTime != nil {
		t.Error("the onchain price reports no timestamp; SourceTime must be nil")
	}
}

// Measured behavior: a nonexistent mint answers HTTP 200 with an empty object.
func TestNonexistentMintBecomesNoCoverage(t *testing.T) {
	cases := map[string]func() error{
		"simple empty":    func() error { _, e := ParseSimple(rec(`{}`), nonexist); return e },
		"simple no usd":   func() error { _, e := ParseSimple(rec(`{"`+nonexist+`":{}}`), nonexist); return e },
		"simple usd null": func() error { _, e := ParseSimple(rec(`{"`+nonexist+`":{"usd":null}}`), nonexist); return e },
		"onchain empty": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{}}}}`), nonexist)
			return e
		},
		"onchain null": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+nonexist+`":null}}}}`), nonexist)
			return e
		},
		"other mint received": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"1"}}}}`), nonexist)
			return e
		},
	}
	for name, f := range cases {
		if err := f(); !errors.Is(err, ErrNoCoverage) {
			t.Errorf("%s: expected ErrNoCoverage, got %v", name, err)
		}
	}
}

func TestResponseOutsideTheFormatDoesNotBecomeAPrice(t *testing.T) {
	bad := map[string]func() error{
		"simple not json":     func() error { _, e := ParseSimple(rec(`<html>`), wSOL); return e },
		"simple price zero":   func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":0}}`), wSOL); return e },
		"simple price neg":    func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":-1}}`), wSOL); return e },
		"simple price string": func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":"1"}}`), wSOL); return e },
		"simple ts string":    func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":"x"}}`), wSOL); return e },
		"simple ts negative":  func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":-5}}`), wSOL); return e },
		"simple ts float":     func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":1.5}}`), wSOL); return e },
		"onchain no attrs":    func() error { _, e := ParseOnchain(rec(`{"data":{}}`), wSOL); return e },
		"onchain number": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":60.5}}}}`), wSOL)
			return e
		},
		"onchain price text": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"abc"}}}}`), wSOL)
			return e
		},
		"onchain price zero": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"0"}}}}`), wSOL)
			return e
		},
	}
	for name, f := range bad {
		if err := f(); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: expected ErrBadResponse, got %v", name, err)
		}
	}
	r := rec(`{}`)
	r.Status = 429
	if _, err := ParseSimple(r, wSOL); !errors.Is(err, ErrBadResponse) {
		t.Errorf("status 429: %v", err)
	}
	if _, err := ParseOnchain(r, wSOL); !errors.Is(err, ErrBadResponse) {
		t.Errorf("status 429 onchain: %v", err)
	}
}

func TestScientificNotationPriceKeepsTheLiteral(t *testing.T) {
	q, err := ParseSimple(rec(`{"`+wSOL+`":{"usd":1.5e-7}}`), wSOL)
	if err != nil || q.PriceUSD != "1.5e-7" {
		t.Fatalf("%+v %v", q, err)
	}
}

// ---------- USD value ----------

func TestUSDValueExact(t *testing.T) {
	v, err := USDValue(1_000_000_000, 9, "59.97") // 1 SOL
	if err != nil || v.Cmp(big.NewRat(5997, 100)) != 0 {
		t.Fatalf("1 SOL at 59.97 = %v %v", v, err)
	}
	v, _ = USDValue(500_000_000, 9, "60") // 0.5 SOL at 60 = exactly 30
	if v.Cmp(big.NewRat(30, 1)) != 0 {
		t.Errorf("0.5 SOL at 60 = %v", v)
	}
	v, _ = USDValue(1, 9, "1e-7")
	if v.Cmp(new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil))) != 0 {
		t.Errorf("1 lamport at 1e-7 = %v", v)
	}
	v, _ = USDValue(0, 9, "59.97")
	if v.Sign() != 0 {
		t.Errorf("zero = %v", v)
	}
	// exact limit: a value equal to the limit does not exceed it
	limit := big.NewRat(30, 1)
	v, _ = USDValue(500_000_000, 9, "60")
	if v.Cmp(limit) > 0 {
		t.Error("30 USD does not exceed a limit of 30 USD")
	}
	v, _ = USDValue(500_000_001, 9, "60")
	if v.Cmp(limit) <= 0 {
		t.Error("1 lamport above must exceed the limit")
	}
	// large value without overflow
	if _, err := USDValue(^uint64(0), 0, "1e12"); err != nil {
		t.Error(err)
	}
}

func TestUSDValueInvalidInputs(t *testing.T) {
	for _, c := range []struct {
		dec   int
		price string
	}{{-1, "1"}, {19, "1"}, {9, ""}, {9, "abc"}, {9, "0"}, {9, "-1"}} {
		if _, err := USDValue(1, c.dec, c.price); !errors.Is(err, ErrValue) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestFormatUSD(t *testing.T) {
	cases := []struct {
		r      *big.Rat
		places int
		want   string
	}{
		{big.NewRat(100, 1), 6, "100.000000"},
		{big.NewRat(5997, 100), 2, "59.97"},
		{big.NewRat(1, 2000000), 6, "0.000001"}, // 0.0000005 -> half up
		{big.NewRat(1, 4000000), 6, "0.000000"},
		{big.NewRat(12345675, 10000000), 6, "1.234568"},
		{big.NewRat(1, 2), 0, "1"},
		{big.NewRat(0, 1), 3, "0.000"},
		{big.NewRat(1, 100), 2, "0.01"},
	}
	for _, c := range cases {
		if got := FormatUSD(c.r, c.places); got != c.want {
			t.Errorf("%v/%d: got %s, want %s", c.r, c.places, got, c.want)
		}
	}
}

// ---------- freshness ----------

func TestFreshness(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := Freshness{MaxAge: 60 * time.Second, MaxFutureSkew: 5 * time.Second}
	at := func(d time.Duration) *Quote { t := now.Add(-d); return &Quote{Source: SourceSimple, SourceTime: &t} }

	cases := []struct {
		name string
		q    *Quote
		code string // "" = fresh
	}{
		{"now", at(0), ""},
		{"age exactly at the maximum", at(60 * time.Second), ""},
		{"1 ms above the maximum", at(60*time.Second + time.Millisecond), ReasonStaleData},
		{"very old", at(24 * time.Hour), ReasonStaleData},
		{"no source timestamp", &Quote{Source: SourceOnchain, ObservedAt: now}, ReasonMissingTimestamp},
		{"future within tolerance", at(-5 * time.Second), ""},
		{"future beyond tolerance", at(-5*time.Second - time.Millisecond), ReasonFutureTimestamp},
	}
	for _, c := range cases {
		v := f.Check(c.q, now)
		switch {
		case c.code == "" && v != nil:
			t.Errorf("%s: expected fresh, got %v", c.name, v)
		case c.code != "" && (v == nil || v.Code != c.code):
			t.Errorf("%s: expected %s, got %v", c.name, c.code, v)
		}
	}
	// Data without a timestamp is never fresh, even when just observed.
	if v := f.Check(&Quote{ObservedAt: now}, now); v == nil || v.Code != ReasonMissingTimestamp {
		t.Error("observed just now does not prove the data is fresh")
	}
	if v := f.Check(at(2*time.Minute), now); v == nil || !strings.Contains(v.Error(), "STALE_DATA") {
		t.Errorf("message: %v", v)
	}
}

// ---------- full flow: real client against a local server (REPLAY) ----------

func newServer(t *testing.T, handler func(path string, q map[string][]string) (int, string)) (*coingecko.Client, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		code, body := handler(r.URL.Path, r.URL.Query())
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := coingecko.New(coingecko.Config{BaseURL: srv.URL, APIKey: "CG-TEST-not-a-real-key",
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c, &paths
}

func TestFetchSimpleAndOnchainAgainstLocalServer(t *testing.T) {
	simple := string(replay(t, "replay_simple_token_price_2026-12-08.json"))
	onchain := string(replay(t, "replay_onchain_token_price_2026-12-08.json"))
	c, paths := newServer(t, func(p string, q map[string][]string) (int, string) {
		if p == "/simple/token_price/solana" {
			return 200, simple
		}
		return 200, onchain
	})
	sol := Asset{Symbol: "SOL", Native: true, MainnetMint: wSOL, Decimals: 9}
	qs, err := SimplePrice(context.Background(), c, sol)
	if err != nil || qs.PriceUSD != "59.97" {
		t.Fatalf("simple: %+v %v", qs, err)
	}
	qo, err := OnchainPrice(context.Background(), c, sol)
	if err != nil || qo.PriceUSD != "60.488109884458140768923227499" {
		t.Fatalf("onchain: %+v %v", qo, err)
	}
	if len(*paths) != 2 ||
		(*paths)[0] != "/simple/token_price/solana?contract_addresses="+wSOL+"&include_last_updated_at=true&vs_currencies=usd" ||
		(*paths)[1] != "/onchain/simple/networks/solana/token_price/"+wSOL {
		t.Errorf("paths: %v", *paths)
	}
}

func TestFetchNonexistentMintBecomesNoCoverage(t *testing.T) {
	c, _ := newServer(t, func(p string, q map[string][]string) (int, string) {
		if p == "/simple/token_price/solana" {
			return 200, `{}`
		}
		return 200, `{"data":{"id":"x","type":"simple_token_price","attributes":{"token_prices":{}}}}`
	})
	a := Asset{Symbol: "FAKE", MainnetMint: nonexist, Decimals: 6}
	if _, err := SimplePrice(context.Background(), c, a); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("simple: %v", err)
	}
	if _, err := OnchainPrice(context.Background(), c, a); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("onchain: %v", err)
	}
}

func TestFetchWithAPIFailureDoesNotBecomeAPrice(t *testing.T) {
	c, _ := newServer(t, func(string, map[string][]string) (int, string) { return 401, `{"error":"x"}` })
	if q, err := SimplePrice(context.Background(), c, Asset{MainnetMint: wSOL}); err == nil || q != nil {
		t.Fatalf("an API failure must be an error, got %+v %v", q, err)
	}
}

// The price grammar is closed: whatever big.Rat.SetString accepts beyond it
// (fraction, base prefix, huge exponent) never gets in.
func TestPriceGrammar(t *testing.T) {
	good := []string{"1", "60.488109884458140768923227499", "1.0015876215612509401621687967533321575076665", "1.5e-7", "2E+3", "0.000001", "59.97"}
	for _, s := range good {
		if _, ok := validPrice(s); !ok {
			t.Errorf("%q should pass", s)
		}
	}
	bad := []string{"", "0", "0.0", "-1", "+1", ".5", "1.", "01", " 1", "1 ", "1/3", "0x10", "0b1", "1e999999999", "1e100", "1_000", "NaN", "Inf", "1e", "1.5.2",
		"1" + strings.Repeat("0", 30)}
	for _, s := range bad {
		if _, ok := validPrice(s); ok {
			t.Errorf("%q should be refused", s)
		}
	}
}
