package market

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
)

type getterFunc func(ctx context.Context, endpoint string, params map[string]string) (*coingecko.CallRecord, error)

func (f getterFunc) Get(ctx context.Context, e string, p map[string]string) (*coingecko.CallRecord, error) {
	return f(ctx, e, p)
}

func onchainBody(mint, price string) string {
	return `{"data":{"id":"x","type":"simple_token_price","attributes":{"token_prices":{"` + mint + `":"` + price + `"}}}}`
}

func solAsset() Asset {
	return Asset{Symbol: "SOL", Native: true, MainnetMint: wSOL, Decimals: 9}
}

func simpleQuote(price string) *Quote {
	return &Quote{Source: SourceSimple, MainnetMint: wSOL, PriceUSD: price, ObservedAt: time.Now(), CallID: "cg_primary"}
}

func TestDivergenceBpsExata(t *testing.T) {
	cases := []struct {
		p, s string
		want *big.Rat
	}{
		{"100", "99.5", big.NewRat(50, 1)},
		{"100", "100.5", big.NewRat(50, 1)},
		{"100", "100", big.NewRat(0, 1)},
		{"200", "100", big.NewRat(5000, 1)},
		{"3", "2", big.NewRat(10000, 3)}, // 1/3 = 3333,33... bps
	}
	for _, c := range cases {
		got, err := DivergenceBps(c.p, c.s)
		if err != nil {
			t.Fatalf("%s x %s: %v", c.p, c.s, err)
		}
		if got.Cmp(c.want) != 0 {
			t.Errorf("%s x %s: %s, esperava %s", c.p, c.s, got.RatString(), c.want.RatString())
		}
	}
}

func TestDivergenceBpsEntradasInvalidas(t *testing.T) {
	for _, c := range [][2]string{{"0", "1"}, {"1", "0"}, {"-1", "1"}, {"1", "-1"}, {"abc", "1"}, {"1", ""}, {"", ""}} {
		if got, err := DivergenceBps(c[0], c[1]); err == nil || got != nil {
			t.Errorf("%q x %q deveria falhar, deu %v / %v", c[0], c[1], got, err)
		}
	}
}

func TestDivergenceBpsLadoDaBase(t *testing.T) {
	// A base e o preco principal: trocar os lados muda o resultado.
	a, _ := DivergenceBps("100", "150")
	b, _ := DivergenceBps("150", "100")
	if a.Cmp(b) == 0 {
		t.Fatal("a base deveria ser o preco principal")
	}
}

func TestFormatBps(t *testing.T) {
	cases := []struct {
		in   *big.Rat
		want string
	}{
		{nil, ""},
		{big.NewRat(0, 1), "0.00"},
		{big.NewRat(50, 1), "50.00"},
		{big.NewRat(1, 3), "0.33"}, // trunca, nao arredonda
		{big.NewRat(2, 3), "0.66"},
		{big.NewRat(12345, 100), "123.45"},
		{big.NewRat(1, 100), "0.01"},
		{big.NewRat(1, 1000), "0.00"},
		{new(big.Rat).SetFrac64(500041, 10000), "50.00"}, // 50,0041
	}
	for _, c := range cases {
		if got := FormatBps(c.in); got != c.want {
			t.Errorf("%v: %q, esperava %q", c.in, got, c.want)
		}
	}
}

func TestAuditPriceMedeDivergencia(t *testing.T) {
	var gotEndpoint string
	g := getterFunc(func(_ context.Context, e string, _ map[string]string) (*coingecko.CallRecord, error) {
		gotEndpoint = e
		r := rec(onchainBody(wSOL, "99.5"))
		r.ID = "cg_second"
		return r, nil
	})
	au := AuditPrice(context.Background(), g, solAsset(), simpleQuote("100"))
	if au.Err != nil || au.Second == nil || au.DivergenceBps == nil {
		t.Fatalf("auditoria falhou: %+v", au)
	}
	if !strings.HasSuffix(gotEndpoint, wSOL) || !strings.Contains(gotEndpoint, "onchain") {
		t.Errorf("deveria consultar o onchain do mint, consultou %q", gotEndpoint)
	}
	if au.Second.CallID != "cg_second" || au.Second.Source != SourceOnchain {
		t.Errorf("segunda cotacao mal rotulada: %+v", au.Second)
	}
	if au.DivergenceBps.Cmp(big.NewRat(50, 1)) != 0 {
		t.Errorf("divergencia %s, esperava 50", au.DivergenceBps.RatString())
	}
}

func TestAuditPriceFalhaSempreViraErro(t *testing.T) {
	boom := errors.New("rede caiu")
	cases := map[string]struct {
		g       Getter
		primary *Quote
		wantIs  error
	}{
		"sem preco principal": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			t.Fatal("nao deveria consultar sem preco principal")
			return nil, nil
		}), nil, ErrAudit},
		"principal nao e o simple": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			t.Fatal("nao deveria consultar quando nao ha fonte independente")
			return nil, nil
		}), &Quote{Source: SourceOnchain, MainnetMint: wSOL, PriceUSD: "100"}, ErrAudit},
		"erro de rede": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			return nil, boom
		}), simpleQuote("100"), boom},
		"sem cobertura": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			return rec(`{"data":{"attributes":{"token_prices":{}}}}`), nil
		}), simpleQuote("100"), ErrNoCoverage},
		"corpo fora do formato": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			return rec(`{"x":1}`), nil
		}), simpleQuote("100"), ErrBadResponse},
		"http 500": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			r := rec("")
			r.Status = 500
			return r, nil
		}), simpleQuote("100"), ErrBadResponse},
		"preco principal zero": {getterFunc(func(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
			return rec(onchainBody(wSOL, "99")), nil
		}), simpleQuote("0"), ErrAudit},
	}
	for name, c := range cases {
		au := AuditPrice(context.Background(), c.g, solAsset(), c.primary)
		if au == nil || au.Err == nil {
			t.Errorf("%s: deveria dar erro: %+v", name, au)
			continue
		}
		if !errors.Is(au.Err, ErrAudit) {
			t.Errorf("%s: erro deveria ser ErrAudit: %v", name, au.Err)
		}
		if !errors.Is(au.Err, c.wantIs) {
			t.Errorf("%s: erro deveria carregar %v: %v", name, c.wantIs, au.Err)
		}
		if au.DivergenceBps != nil {
			t.Errorf("%s: com erro nao pode haver divergencia", name)
		}
	}
}
