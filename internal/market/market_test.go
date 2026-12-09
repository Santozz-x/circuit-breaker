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
	devnetTest = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr" // mint de teste qualquer, valido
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
			t.Errorf("%s deveria ser valida", ok)
		}
	}
	for _, bad := range []string{"", "0OIl", wSOL + "1", wSOL[:40], "abc", wSOL[:43] + "0"} {
		if validPubkey(bad) {
			t.Errorf("%q deveria ser invalida", bad)
		}
	}
}

// ---------- registry ----------

const cfgOK = `{"schema_version":1,"assets":[
 {"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9},
 {"symbol":"USDC","native":false,"devnet_mint":"` + devnetTest + `","mainnet_mint":"` + usdcMain + `","decimals":6}]}`

func TestRegistryExemploCarrega(t *testing.T) {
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
		t.Errorf("simbolo fora: %v", err)
	}
	if _, err := r.ByDevnetMint(wSOL); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("mint fora: %v", err)
	}
}

func TestRegistryHashMudaComAConfig(t *testing.T) {
	a, _ := ParseRegistry([]byte(cfgOK))
	b, _ := ParseRegistry([]byte(strings.Replace(cfgOK, `"decimals":6`, `"decimals":7`, 1)))
	again, _ := ParseRegistry([]byte(cfgOK))
	if a.Hash() == b.Hash() {
		t.Error("hash nao mudou com decimals")
	}
	if a.Hash() != again.Hash() || len(a.Hash()) != 64 {
		t.Error("hash nao e estavel")
	}
}

func TestRegistryRecusaConfigRuim(t *testing.T) {
	sol := `{"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9}`
	casos := map[string]string{
		"vazio":              `{"schema_version":1,"assets":[]}`,
		"versao":             `{"schema_version":2,"assets":[` + sol + `]}`,
		"campo extra":        `{"schema_version":1,"extra":1,"assets":[` + sol + `]}`,
		"campo extra ativo":  `{"schema_version":1,"assets":[{"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9,"x":1}]}`,
		"simbolo minusculo":  strings.Replace(cfgOK, `"symbol":"SOL"`, `"symbol":"sol"`, 1),
		"simbolo repetido":   `{"schema_version":1,"assets":[` + sol + `,` + sol + `]}`,
		"mint main invalido": strings.Replace(cfgOK, wSOL, "naoebase58!", 1),
		"nativo com devnet":  strings.Replace(cfgOK, `"native":true,"devnet_mint":""`, `"native":true,"devnet_mint":"`+devnetTest+`"`, 1),
		"token sem devnet":   strings.Replace(cfgOK, `"devnet_mint":"`+devnetTest+`"`, `"devnet_mint":""`, 1),
		"decimals alto":      strings.Replace(cfgOK, `"decimals":9`, `"decimals":19`, 1),
		"main repetido":      strings.Replace(cfgOK, usdcMain, wSOL, 1),
		"json quebrado":      `{`,
	}
	for nome, c := range casos {
		if _, err := ParseRegistry([]byte(c)); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: esperava ErrConfig, veio %v", nome, err)
		}
	}
}

// ---------- parse dos precos (respostas reais REPLAY) ----------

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
		t.Error("o preco onchain nao informa instante; SourceTime deve ser nil")
	}
}

// Comportamento medido: mint inexistente responde HTTP 200 com objeto vazio.
func TestMintInexistenteViraNoCoverage(t *testing.T) {
	casos := map[string]func() error{
		"simple vazio":    func() error { _, e := ParseSimple(rec(`{}`), nonexist); return e },
		"simple sem usd":  func() error { _, e := ParseSimple(rec(`{"`+nonexist+`":{}}`), nonexist); return e },
		"simple usd null": func() error { _, e := ParseSimple(rec(`{"`+nonexist+`":{"usd":null}}`), nonexist); return e },
		"onchain vazio": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{}}}}`), nonexist)
			return e
		},
		"onchain null": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+nonexist+`":null}}}}`), nonexist)
			return e
		},
		"outro mint vindo": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"1"}}}}`), nonexist)
			return e
		},
	}
	for nome, f := range casos {
		if err := f(); !errors.Is(err, ErrNoCoverage) {
			t.Errorf("%s: esperava ErrNoCoverage, veio %v", nome, err)
		}
	}
}

func TestRespostaForaDoFormatoNaoViraPreco(t *testing.T) {
	ruim := map[string]func() error{
		"simple nao json":     func() error { _, e := ParseSimple(rec(`<html>`), wSOL); return e },
		"simple preco zero":   func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":0}}`), wSOL); return e },
		"simple preco neg":    func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":-1}}`), wSOL); return e },
		"simple preco string": func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":"1"}}`), wSOL); return e },
		"simple ts string":    func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":"x"}}`), wSOL); return e },
		"simple ts negativo":  func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":-5}}`), wSOL); return e },
		"simple ts float":     func() error { _, e := ParseSimple(rec(`{"`+wSOL+`":{"usd":1,"last_updated_at":1.5}}`), wSOL); return e },
		"onchain sem attrs":   func() error { _, e := ParseOnchain(rec(`{"data":{}}`), wSOL); return e },
		"onchain numero": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":60.5}}}}`), wSOL)
			return e
		},
		"onchain preco texto": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"abc"}}}}`), wSOL)
			return e
		},
		"onchain preco zero": func() error {
			_, e := ParseOnchain(rec(`{"data":{"attributes":{"token_prices":{"`+wSOL+`":"0"}}}}`), wSOL)
			return e
		},
	}
	for nome, f := range ruim {
		if err := f(); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: esperava ErrBadResponse, veio %v", nome, err)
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

func TestPrecoEmNotacaoCientificaPreservaOLiteral(t *testing.T) {
	q, err := ParseSimple(rec(`{"`+wSOL+`":{"usd":1.5e-7}}`), wSOL)
	if err != nil || q.PriceUSD != "1.5e-7" {
		t.Fatalf("%+v %v", q, err)
	}
}

// ---------- valor em USD ----------

func TestUSDValueExato(t *testing.T) {
	v, err := USDValue(1_000_000_000, 9, "59.97") // 1 SOL
	if err != nil || v.Cmp(big.NewRat(5997, 100)) != 0 {
		t.Fatalf("1 SOL a 59.97 = %v %v", v, err)
	}
	v, _ = USDValue(500_000_000, 9, "60") // 0,5 SOL a 60 = 30 exato
	if v.Cmp(big.NewRat(30, 1)) != 0 {
		t.Errorf("0,5 SOL a 60 = %v", v)
	}
	v, _ = USDValue(1, 9, "1e-7")
	if v.Cmp(new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil))) != 0 {
		t.Errorf("1 lamport a 1e-7 = %v", v)
	}
	v, _ = USDValue(0, 9, "59.97")
	if v.Sign() != 0 {
		t.Errorf("zero = %v", v)
	}
	// limite exato: valor igual ao limite nao passa do limite
	limite := big.NewRat(30, 1)
	v, _ = USDValue(500_000_000, 9, "60")
	if v.Cmp(limite) > 0 {
		t.Error("30 USD nao excede um limite de 30 USD")
	}
	v, _ = USDValue(500_000_001, 9, "60")
	if v.Cmp(limite) <= 0 {
		t.Error("1 lamport acima deve exceder o limite")
	}
	// valor grande sem estouro
	if _, err := USDValue(^uint64(0), 0, "1e12"); err != nil {
		t.Error(err)
	}
}

func TestUSDValueEntradasInvalidas(t *testing.T) {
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
	casos := []struct {
		r      *big.Rat
		places int
		want   string
	}{
		{big.NewRat(100, 1), 6, "100.000000"},
		{big.NewRat(5997, 100), 2, "59.97"},
		{big.NewRat(1, 2000000), 6, "0.000001"}, // 0,0000005 -> meio para cima
		{big.NewRat(1, 4000000), 6, "0.000000"},
		{big.NewRat(12345675, 10000000), 6, "1.234568"},
		{big.NewRat(1, 2), 0, "1"},
		{big.NewRat(0, 1), 3, "0.000"},
		{big.NewRat(1, 100), 2, "0.01"},
	}
	for _, c := range casos {
		if got := FormatUSD(c.r, c.places); got != c.want {
			t.Errorf("%v/%d: got %s, want %s", c.r, c.places, got, c.want)
		}
	}
}

// ---------- frescor ----------

func TestFrescor(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := Freshness{MaxAge: 60 * time.Second, MaxFutureSkew: 5 * time.Second}
	at := func(d time.Duration) *Quote { t := now.Add(-d); return &Quote{Source: SourceSimple, SourceTime: &t} }

	casos := []struct {
		nome string
		q    *Quote
		code string // "" = fresco
	}{
		{"agora", at(0), ""},
		{"idade exatamente no maximo", at(60 * time.Second), ""},
		{"1 ms acima do maximo", at(60*time.Second + time.Millisecond), ReasonStaleData},
		{"muito velho", at(24 * time.Hour), ReasonStaleData},
		{"sem instante da fonte", &Quote{Source: SourceOnchain, ObservedAt: now}, ReasonMissingTimestamp},
		{"futuro dentro da tolerancia", at(-5 * time.Second), ""},
		{"futuro alem da tolerancia", at(-5*time.Second - time.Millisecond), ReasonFutureTimestamp},
	}
	for _, c := range casos {
		v := f.Check(c.q, now)
		switch {
		case c.code == "" && v != nil:
			t.Errorf("%s: esperava fresco, veio %v", c.nome, v)
		case c.code != "" && (v == nil || v.Code != c.code):
			t.Errorf("%s: esperava %s, veio %v", c.nome, c.code, v)
		}
	}
	// Dado sem instante nunca e fresco, mesmo recem-observado.
	if v := f.Check(&Quote{ObservedAt: now}, now); v == nil || v.Code != ReasonMissingTimestamp {
		t.Error("observado agora nao prova frescor do dado")
	}
	if v := f.Check(at(2*time.Minute), now); v == nil || !strings.Contains(v.Error(), "STALE_DATA") {
		t.Errorf("mensagem: %v", v)
	}
}

// ---------- fluxo completo: cliente real contra servidor local (REPLAY) ----------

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
	c, err := coingecko.New(coingecko.Config{BaseURL: srv.URL, APIKey: "CG-TESTE-nao-e-chave-real",
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c, &paths
}

func TestFetchSimpleEOnchainContraServidorLocal(t *testing.T) {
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
		t.Errorf("caminhos: %v", *paths)
	}
}

func TestFetchMintInexistenteViraNoCoverage(t *testing.T) {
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

func TestFetchComFalhaDaAPINaoViraPreco(t *testing.T) {
	c, _ := newServer(t, func(string, map[string][]string) (int, string) { return 401, `{"error":"x"}` })
	if q, err := SimplePrice(context.Background(), c, Asset{MainnetMint: wSOL}); err == nil || q != nil {
		t.Fatalf("falha da API deve ser erro, veio %+v %v", q, err)
	}
}

// A gramatica do preco e fechada: o que big.Rat.SetString aceita a mais
// (fracao, prefixo de base, expoente gigante) nunca entra.
func TestGramaticaDoPreco(t *testing.T) {
	good := []string{"1", "60.488109884458140768923227499", "1.0015876215612509401621687967533321575076665", "1.5e-7", "2E+3", "0.000001", "59.97"}
	for _, s := range good {
		if _, ok := validPrice(s); !ok {
			t.Errorf("%q deveria passar", s)
		}
	}
	bad := []string{"", "0", "0.0", "-1", "+1", ".5", "1.", "01", " 1", "1 ", "1/3", "0x10", "0b1", "1e999999999", "1e100", "1_000", "NaN", "Inf", "1e", "1.5.2",
		"1" + strings.Repeat("0", 30)}
	for _, s := range bad {
		if _, ok := validPrice(s); ok {
			t.Errorf("%q deveria ser recusado", s)
		}
	}
}
