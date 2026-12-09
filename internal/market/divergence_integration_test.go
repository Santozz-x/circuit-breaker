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

// Calibracao da tolerancia do auditor (T6.1): mede a divergencia real entre o
// preco do /simple e o preco onchain do mesmo mint, em varias amostras
// espacadas. Cada amostra gasta 2 chamadas. Nao afirma nada sobre o resultado:
// registra os numeros para a tolerancia sair de dado, nao de chute.
//
//	CB_CALIBRATE_SAMPLES (padrao 15) e CB_CALIBRATE_GAP_SECONDS (padrao 20)
func TestCalibraDivergenciaEntreFontes(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY nao definida")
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
			t.Logf("amostra %d: falha simple=%v onchain=%v", i+1, err1 != nil, err2 != nil)
		} else {
			a, _ := new(big.Rat).SetString(qs.PriceUSD)
			b, _ := new(big.Rat).SetString(qo.PriceUSD)
			d := new(big.Rat).Sub(a, b)
			d.Abs(d)
			d.Quo(d, a)
			d.Mul(d, big.NewRat(10000, 1))
			f, _ := d.Float64()
			bps = append(bps, f)
			t.Logf("amostra %d: simple=%s onchain=%s divergencia=%.2f bps", i+1, qs.PriceUSD, qo.PriceUSD, f)
		}
		if i < n-1 {
			time.Sleep(gap)
		}
	}
	if len(bps) == 0 {
		t.Fatal("nenhuma amostra valida")
	}
	sort.Float64s(bps)
	t.Logf("RESUMO: %d de %d amostras validas em %s; min=%.2f mediana=%.2f p90=%.2f max=%.2f bps; chamadas HTTP=%d",
		len(bps), n, time.Since(start).Round(time.Second), bps[0], bps[len(bps)/2], bps[(len(bps)*9)/10], bps[len(bps)-1], c.Calls())
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}
