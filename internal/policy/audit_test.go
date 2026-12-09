package policy

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

const wSOL = "So11111111111111111111111111111111111111112"

const yamlAudit = yamlBase + "audit:\n  max_divergence_bps: 50\n"

// Hash da politica base calculado com o codigo anterior a T6.1: politicas sem
// auditoria nao podem mudar de hash, senao a mudanca apareceria como
// policy_change sem ninguem ter mexido na politica.
const hashBaseAntesDaAuditoria = "e95e21a9a47e41b8d903f42347530b50987888c42d0813b96f755a0ba2919665"

func TestAuditoriaNaoMudaOHashDeQuemNaoUsa(t *testing.T) {
	if got := mustPolicy(t, yamlBase).Hash(); got != hashBaseAntesDaAuditoria {
		t.Fatalf("hash da politica sem auditoria mudou: %s", got)
	}
}

func TestAuditoriaMudaOHash(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	a50 := mustPolicy(t, yamlAudit).Hash()
	a51 := mustPolicy(t, strings.Replace(yamlAudit, "50", "51", 1)).Hash()
	if a50 == base || a51 == a50 || a51 == base {
		t.Fatal("ligar ou mudar a tolerancia tem que mudar o hash")
	}
}

func TestAuditoriaParse(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	if !p.AuditEnabled() || p.AuditMaxDivergenceBps() != 50 {
		t.Errorf("auditoria deveria estar ligada com 50 bps: %v %d", p.AuditEnabled(), p.AuditMaxDivergenceBps())
	}
	if b := mustPolicy(t, yamlBase); b.AuditEnabled() || b.AuditMaxDivergenceBps() != 0 {
		t.Error("politica sem bloco audit nao exige auditoria")
	}
	var nilPolicy *Policy
	if nilPolicy.AuditEnabled() || nilPolicy.AuditMaxDivergenceBps() != 0 {
		t.Error("politica nula nao exige auditoria")
	}
	for nome, y := range map[string]string{
		"zero":                 yamlBase + "audit:\n  max_divergence_bps: 0\n",
		"negativo":             yamlBase + "audit:\n  max_divergence_bps: -5\n",
		"acima de 100%":        yamlBase + "audit:\n  max_divergence_bps: 10001\n",
		"bloco vazio":          yamlBase + "audit: {}\n",
		"campo desconhec.":     yamlBase + "audit:\n  max_divergence_bps: 50\n  extra: 1\n",
		"texto":                yamlBase + "audit:\n  max_divergence_bps: \"50\"\n",
		"decimal":              yamlBase + "audit:\n  max_divergence_bps: 50.5\n",
		"cientifica":           yamlBase + "audit:\n  max_divergence_bps: 5e1\n",
		"inteiro como float":   yamlBase + "audit:\n  max_divergence_bps: 50.0\n",
		"data.max_age decimal": strings.Replace(yamlBase, "max_age_seconds: 60", "max_age_seconds: 60.5", 1),
		"version decimal":      strings.Replace(yamlBase, "version: 1", "version: 1.5", 1),
	} {
		if _, err := Parse([]byte(y)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: deveria ser invalido: %v", nome, err)
		}
	}
	for _, ok := range []string{"1", "50", "10000"} {
		if _, err := Parse([]byte(yamlBase + "audit:\n  max_divergence_bps: " + ok + "\n")); err != nil {
			t.Errorf("%s: deveria ser valido: %v", ok, err)
		}
	}
}

func secondQuote(price string) *market.Quote {
	return &market.Quote{Source: market.SourceOnchain, MainnetMint: usdcMain, PriceUSD: price, ObservedAt: t0, CallID: "cg_second"}
}

func auditOf(price string) *market.Audit {
	q := secondQuote(price)
	div, _ := market.DivergenceBps("1", price)
	return &market.Audit{Second: q, DivergenceBps: div}
}

func withAudit(a *market.Audit) Inputs {
	in := good()
	in.Audit = a
	return in
}

func TestAuditoriaRegras(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	casos := []struct {
		nome   string
		in     Inputs
		want   string // codigos, "" = APPROVE
		status string
	}{
		{"concorda", withAudit(auditOf("1")), "", AuditOK},
		{"no limite exato passa (50 bps)", withAudit(auditOf("1.005")), "", AuditOK},
		{"1 micro acima do limite bloqueia", withAudit(auditOf("1.005001")), CodePriceDivergence, AuditDivergent},
		{"divergente para baixo", withAudit(auditOf("0.99")), CodePriceDivergence, AuditDivergent},
		{"cotacao adulterada", withAudit(auditOf("100")), CodePriceDivergence, AuditDivergent},
		{"auditoria nao executada", withAudit(nil), CodeAuditUnavailable, AuditUnavailable},
		{"segunda fonte com erro", withAudit(&market.Audit{Err: errors.New("rede caiu")}), CodeAuditUnavailable, AuditUnavailable},
		{"sem cobertura na segunda fonte", withAudit(&market.Audit{Err: market.ErrNoCoverage}), CodeAuditUnavailable, AuditUnavailable},
		{"sem segundo preco", withAudit(&market.Audit{}), CodeAuditUnavailable, AuditUnavailable},
		{"erro mesmo com segundo preco valido", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Err = errors.New("falha depois de medir")
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"segundo preco de outro mint", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Second.MainnetMint = wSOL
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"segunda fonte igual a principal", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Second.Source = market.SourceSimple
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"segundo preco ilegivel", withAudit(&market.Audit{Second: secondQuote("abc")}), CodeAuditUnavailable, AuditUnavailable},
		{"segundo preco zero", withAudit(&market.Audit{Second: secondQuote("0")}), CodeAuditUnavailable, AuditUnavailable},
	}
	for _, c := range casos {
		d := p.Evaluate(c.in)
		if got := codes(d); got != c.want {
			t.Errorf("%s: motivos %q, esperava %q", c.nome, got, c.want)
		}
		if (c.want == "") != (d.Verdict == Approve) {
			t.Errorf("%s: veredito %s", c.nome, d.Verdict)
		}
		if d.AuditStatus != c.status || d.AuditToleranceBps != 50 {
			t.Errorf("%s: auditoria %q tol %d", c.nome, d.AuditStatus, d.AuditToleranceBps)
		}
		if d.Verdict == Block && d.Authorized(t0) {
			t.Errorf("%s: BLOCK autorizou", c.nome)
		}
	}
}

// O numero de divergencia que o chamador traz nao entra na conta: o motor
// recalcula dos dois precos.
func TestAuditoriaIgnoraDivergenciaDoChamador(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	a := auditOf("100")
	a.DivergenceBps = big.NewRat(0, 1) // o chamador diz que nao ha divergencia
	if d := p.Evaluate(withAudit(a)); codes(d) != CodePriceDivergence {
		t.Fatalf("o motor deveria recalcular e bloquear: %s %q", d.Verdict, codes(d))
	}
	b := auditOf("1")
	b.DivergenceBps = big.NewRat(99999, 1) // o chamador diz que ha muita divergencia
	if d := p.Evaluate(withAudit(b)); d.Verdict != Approve {
		t.Fatalf("o motor deveria recalcular e aprovar: %s %q", d.Verdict, codes(d))
	}
}

func TestAuditoriaDesligadaIgnoraOBloco(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	in := withAudit(auditOf("100"))
	d := p.Evaluate(in)
	if d.Verdict != Approve || d.AuditStatus != "" {
		t.Fatalf("sem exigencia na politica, a auditoria nao pode bloquear: %s %q %q", d.Verdict, codes(d), d.AuditStatus)
	}
	if _, ok := d.Body()["audit"]; ok {
		t.Error("politica sem auditoria nao grava o bloco audit")
	}
}

// Sem preco principal utilizavel nao ha o que comparar: o motivo e o do preco,
// sem ruido de auditoria.
func TestAuditoriaNaoAcrescentaRuidoSemPrecoPrincipal(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	in := good()
	in.Quote = nil
	in.QuoteErr = errors.New("x")
	d := p.Evaluate(in)
	if codes(d) != CodeDataUnavailable || d.AuditStatus != "" {
		t.Fatalf("esperava so %s: %q %q", CodeDataUnavailable, codes(d), d.AuditStatus)
	}
}

func TestAuditoriaSoAperta(t *testing.T) {
	// Para toda entrada, a decisao com auditoria so pode ser igual ou mais
	// restritiva que a sem auditoria: nunca aprova o que a base bloqueia.
	base := mustPolicy(t, yamlBase)
	aud := mustPolicy(t, yamlAudit)
	for _, a := range []*market.Audit{nil, auditOf("1"), auditOf("2"), {Err: errors.New("x")}} {
		for _, amount := range []uint64{0, 1, 10_000_000, 50_000_000, 50_000_001} {
			in := withAudit(a)
			in.Intent.Amount = amount
			b, w := base.Evaluate(in), aud.Evaluate(in)
			if b.Verdict == Block && w.Verdict == Approve {
				t.Fatalf("auditoria afrouxou: base BLOCK %q, com auditoria APPROVE", codes(b))
			}
			if len(w.Reasons) < len(b.Reasons) {
				t.Fatalf("auditoria perdeu motivos: %q -> %q", codes(b), codes(w))
			}
		}
	}
}

func TestEvidenciaDaAuditoria(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	d := p.Evaluate(withAudit(auditOf("1.01")))
	au, _ := d.Body()["audit"].(map[string]any)
	if au == nil {
		t.Fatal("falta o bloco audit")
	}
	want := map[string]any{
		"status": AuditDivergent, "tolerance_bps": int64(50), "second_source": market.SourceOnchain,
		"second_price_usd": "1.01", "second_call_id": "cg_second", "divergence_bps": "100.00",
	}
	for k, v := range want {
		if au[k] != v {
			t.Errorf("audit.%s = %v (%T), esperava %v", k, au[k], au[k], v)
		}
	}
	if _, err := d.Record("dec_x", ""); err != nil {
		t.Fatalf("a decisao com auditoria deveria virar registro: %v", err)
	}

	// Indisponivel: grava o erro, nao grava segundo preco.
	u := p.Evaluate(withAudit(&market.Audit{Err: errors.New("rede caiu")}))
	ua, _ := u.Body()["audit"].(map[string]any)
	if ua["status"] != AuditUnavailable || ua["error"] == nil || ua["second_price_usd"] != nil || ua["divergence_bps"] != nil {
		t.Errorf("auditoria indisponivel mal gravada: %v", ua)
	}
	if _, err := u.Record("dec_y", ""); err != nil {
		t.Fatalf("a decisao indisponivel deveria virar registro: %v", err)
	}
}

func TestPoliticaRegistradaCarregaATolerancia(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := Register(ctx, st, mustPolicy(t, yamlAudit), "pol-a", t0); err != nil {
		t.Fatal(err)
	}
	last, _ := st.LastEvidenceOfType(ctx, TypePolicyChange)
	if got, _ := last.Body["audit_max_divergence_bps"].(interface{ Int64() (int64, error) }); got == nil {
		// o parse do store devolve json.Number
		t.Fatalf("policy_change deveria carregar a tolerancia: %v", last.Body)
	} else if v, _ := got.Int64(); v != 50 {
		t.Errorf("tolerancia %d", v)
	}
	if _, err := Register(ctx, st, mustPolicy(t, yamlBase), "pol-b", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, _ = st.LastEvidenceOfType(ctx, TypePolicyChange)
	if _, ok := last.Body["audit_max_divergence_bps"]; ok {
		t.Error("politica sem auditoria nao grava a tolerancia")
	}
}
