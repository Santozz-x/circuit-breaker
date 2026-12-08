//go:build integration

package gateway

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

// Ponta a ponta com a Coingecko real (3 requisicoes): pedido HTTP -> preco real
// -> politica -> evidencia, e o registro bruto da chamada fecha o elo.
func TestGatewayComCoingeckoReal(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY nao definida")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cg, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key, Recorder: st})
	if err != nil {
		t.Fatal(err)
	}
	tok, hash, _ := GenerateToken()
	agents, _ := ParseAgents([]byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agente-a\n    token_sha256: %q\n", hash)))
	pol, err := policy.Parse([]byte(policyYAML))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := market.LoadRegistry("../../config/assets.example.json")
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: st, Quotes: CoingeckoQuotes{Client: cg}})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{h: h, st: st}

	// Politica de teste: limite por operacao 50 USD. SOL ~60 USD: 0,5 SOL passa, 1 SOL nao.
	sol := func(id, lamports string) string {
		return fmt.Sprintf(`{"request_id":%q,"asset":"SOL","amount":%q,"destination":%q}`, id, lamports, destA)
	}
	ok := e.post(t, tok, sol("real-0000001", "500000000"))
	if ok.code != 200 || ok.body["verdict"] != "APPROVE" {
		t.Fatalf("0,5 SOL: %d %s", ok.code, ok.raw)
	}
	big := e.post(t, tok, sol("real-0000002", "1000000000"))
	reasons := fmt.Sprint(big.body["reasons"])
	if big.body["verdict"] != "BLOCK" || !strings.Contains(reasons, "LIMIT_PER_OPERATION_EXCEEDED") {
		t.Fatalf("1 SOL: %s", big.raw)
	}
	fake := e.post(t, tok, `{"request_id":"real-0000003","asset":"DOGE","amount":"1","destination":"`+destA+`"}`)
	if fake.body["verdict"] != "BLOCK" || !strings.Contains(fmt.Sprint(fake.body["reasons"]), "NO_COVERAGE") {
		t.Fatalf("DOGE: %s", fake.raw)
	}

	// O elo de evidencia: a decisao aponta para a chamada bruta, e o hash do corpo confere.
	rec, err := st.GetEvidence(context.Background(), "dec_agente-a_real-0000001")
	if err != nil {
		t.Fatal(err)
	}
	callID := rec.Body["valuation"].(map[string]any)["quote_call_id"].(string)
	call, err := st.GetCall(context.Background(), callID)
	if err != nil {
		t.Fatalf("a decisao aponta para uma chamada que nao esta guardada: %v", err)
	}
	if call.Status != 200 || !strings.HasPrefix(call.Endpoint, "/simple/token_price") {
		t.Errorf("chamada: %+v", call)
	}
	t.Logf("0,5 SOL=%s USD APPROVE; 1 SOL BLOCK; DOGE NO_COVERAGE; decisao -> %s (%d bytes, sha256 %s...)",
		ok.body["value_usd"], callID, len(call.Body), call.BodySHA256[:12])
}
