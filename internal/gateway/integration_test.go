//go:build integration

package gateway

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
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
	h, err := New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: st, Quotes: CoingeckoQuotes{Client: cg}, Audit: CoingeckoQuotes{Client: cg}})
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

// Auditoria por segunda fonte com a Coingecko real (4 requisicoes): com
// tolerancia folgada a decisao aprova e o verify confere as duas chamadas
// brutas; com tolerancia de 1 bp (menor que o que medimos, 20 a 105 bps) o
// mesmo pedido e bloqueado por PRICE_DIVERGENCE e tambem verifica.
func TestGatewayAuditoriaComCoingeckoReal(t *testing.T) {
	key := os.Getenv("COINGECKO_API_KEY")
	if key == "" {
		t.Skip("COINGECKO_API_KEY nao definida")
	}
	for _, c := range []struct {
		bps     int
		verdict string
	}{{500, "APPROVE"}, {1, "BLOCK"}} {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		cg, err := coingecko.New(coingecko.Config{BaseURL: os.Getenv("COINGECKO_BASE_URL"), APIKey: key, Recorder: st})
		if err != nil {
			t.Fatal(err)
		}
		tok, hash, _ := GenerateToken()
		agents, _ := ParseAgents([]byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agente-a\n    token_sha256: %q\n", hash)))
		pol, err := policy.Parse([]byte(fmt.Sprintf("%saudit:\n  max_divergence_bps: %d\n", policyYAML, c.bps)))
		if err != nil {
			t.Fatal(err)
		}
		reg, err := market.LoadRegistry("../../config/assets.example.json")
		if err != nil {
			t.Fatal(err)
		}
		h, err := New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: st, Quotes: CoingeckoQuotes{Client: cg}, Audit: CoingeckoQuotes{Client: cg}})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if _, err := policy.Register(ctx, st, pol, "pol_audit_real", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		e := &env{h: h, st: st}
		r := e.post(t, tok, fmt.Sprintf(`{"request_id":"real-audit-01","asset":"SOL","amount":"500000000","destination":%q}`, destA))
		if r.body["verdict"] != c.verdict {
			t.Fatalf("tolerancia %d bps: esperava %s, veio %s", c.bps, c.verdict, r.raw)
		}
		if c.verdict == "BLOCK" && fmt.Sprint(r.body["reasons"]) != "[PRICE_DIVERGENCE]" {
			t.Fatalf("motivos: %s", r.raw)
		}
		rep := verify.Verify(ctx, st, "dec_agente-a_real-audit-01", verify.Options{})
		for _, ch := range rep.Checks {
			if strings.HasPrefix(ch.Name, "audit_") && ch.Status != verify.OK {
				t.Errorf("tolerancia %d: %s %s: %s", c.bps, ch.Name, ch.Status, ch.Detail)
			}
			t.Logf("[tol %d] %s %s: %s", c.bps, ch.Status, ch.Name, ch.Detail)
		}
		st.Close()
	}
}
