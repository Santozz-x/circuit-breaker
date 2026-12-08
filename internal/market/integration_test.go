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

// Chamadas reais a Coingecko (4 requisicoes). Roda com `make test-integration`.
func TestMercadoReal(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY nao definida")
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
		t.Errorf("preco /simple deveria estar fresco: %v", v)
	}
	if qo.SourceTime != nil {
		t.Errorf("onchain passou a informar instante; revisar T1.5: %v", qo.SourceTime)
	}
	ps, _ := new(big.Rat).SetString(qs.PriceUSD)
	po, _ := new(big.Rat).SetString(qo.PriceUSD)
	diff := new(big.Rat).Sub(ps, po)
	diff.Abs(diff).Quo(diff, ps)
	pct, _ := diff.Float64()
	t.Logf("SOL simple=%s onchain=%s divergencia=%.2f%% idade(simple)=%s",
		qs.PriceUSD, qo.PriceUSD, pct*100, time.Since(*qs.SourceTime).Round(time.Second))

	// Mint inexistente real: a API responde 200 vazio e o sistema deve virar NO_COVERAGE.
	fake := Asset{Symbol: "FAKE", MainnetMint: "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr", Decimals: 6}
	if _, err := SimplePrice(ctx, c, fake); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("simple com mint inexistente: %v", err)
	}
	if _, err := OnchainPrice(ctx, c, fake); !errors.Is(err, ErrNoCoverage) {
		t.Errorf("onchain com mint inexistente: %v", err)
	}
	t.Logf("chamadas HTTP gastas: %d", c.Calls())
}
