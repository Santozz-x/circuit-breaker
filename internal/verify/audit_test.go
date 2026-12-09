package verify_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"circuitbreaker/internal/verify"
)

// Fixtures: /simple 59.97 e onchain 60.488109884458140768923227499 (REPLAY de
// 2026-12-08) divergem 86.37 bps. Com tolerancia 150 a decisao aprova; com 50
// ela bloqueia.

var auditChecks = []string{"audit_policy", "audit_consistent", "audit_raw", "audit_matches_raw", "audit_recomputed"}

func TestAuditoriaOKVerificaPonteAPonta(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if w.decision.Body["verdict"] != "APPROVE" {
		t.Fatalf("esperava APPROVE: %v", w.decision.Body["reasons"])
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	for _, name := range auditChecks {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
	t.Log(dump(r))
}

func TestAuditoriaDivergenteBloqueadaVerifica(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	if w.decision.Body["verdict"] != "BLOCK" {
		t.Fatalf("esperava BLOCK: %v", w.decision.Body)
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	for _, name := range auditChecks {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
}

func TestAuditoriaIndisponivelBloqueadaVerifica(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, auditErr: true})
	if w.decision.Body["verdict"] != "BLOCK" {
		t.Fatalf("esperava BLOCK: %v", w.decision.Body)
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if status(r, "audit_consistent") != verify.OK || status(r, "audit_raw") != "ausente" {
		t.Errorf("indisponivel nao tem segunda chamada para conferir:%s", dump(r))
	}
}

func TestSemAuditoriaNaPoliticaChecagemNaoSeAplica(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "audit_policy"); s != verify.NA {
		t.Errorf("audit_policy: %s", s)
	}
}

func TestAuditoriaBlockSemPrecoNaoChegouALaPorem(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, block: true})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "audit_policy"); s != verify.NA {
		t.Errorf("audit_policy: %s", s)
	}
}

func TestAtacanteApagaAAuditoriaDeUmApprove(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { delete(b, "audit") })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestAtacanteAfrouxaATolerancia(t *testing.T) {
	// A decisao divergente e refeita como se a tolerancia fosse 200 e o status OK.
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		a := b["audit"].(map[string]any)
		a["tolerance_bps"] = int64(200)
		a["status"] = "OK"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestAtacanteVirouApproveUmaDecisaoDivergente(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
		b["audit"].(map[string]any)["status"] = "OK"
	})
	// O status OK nao fecha com a divergencia recalculada (86.37 > 50).
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_recomputed")
}

func TestAtacanteMantemStatusDivergenteMasAprova(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestAtacanteTroca_StatusParaAprovarOQueDivergiu(t *testing.T) {
	// Aprovado sob a tolerancia certa (150), mas o registro diz DIVERGENT: incoerente.
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["status"] = "DIVERGENT" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestAtacanteMudaADivergenciaRegistrada(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["divergence_bps"] = "0.10" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_recomputed")
}

func TestAtacanteMudaOSegundoPrecoRegistrado(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		a := b["audit"].(map[string]any)
		a["second_price_usd"] = "59.98"
		a["divergence_bps"] = "1.66"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_matches_raw")
}

func TestAtacanteTrocaOCorpoBrutoDaSegundaFonteComHashRefeito(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	fake := []byte(strings.Replace(string(w.call2.Body), "60.488109884458140768923227499", "59.98", 1))
	sum := sha256.Sum256(fake)
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = ?, body_sha256 = ? WHERE id = ?`, fake, hex.EncodeToString(sum[:]), w.call2.ID); err != nil {
		t.Fatal(err)
	}
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.Failed, "audit_matches_raw")
	if status(r, "audit_raw") != verify.OK {
		t.Error("com o hash refeito o corpo bruto fecha; o preco registrado e que nao bate")
	}
}

func TestCorpoBrutoDaSegundaFonteAdulteradoSemRefazerOHash(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = replace(body, '60.4881', '59.9999') WHERE id = ?`, w.call2.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_raw")
}

func TestChamadaDaSegundaFonteApagadaReprova(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if _, err := w.attacker().Exec(`DELETE FROM api_calls WHERE id = ?`, w.call2.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_raw")
}

func TestAuditoriaEmDecisaoDeUmaPoliticaQueNaoAExige(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["audit"] = map[string]any{"status": "OK", "tolerance_bps": int64(500), "divergence_bps": "1.00"}
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestAuditoriaIndisponivelMasAprovada(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, auditErr: true})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestEstadoDeAuditoriaDesconhecido(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["status"] = "TALVEZ" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

// 59.97 x 1.01 = 60.5697: divergencia de exatamente 100 bps contra tolerancia
// de 100. Valor igual ao limite passa, e o verify tem que concordar.
func TestDivergenciaExatamenteNaTolerancia(t *testing.T) {
	w := newWorld(t, opts{auditBps: 100, secondUSD: "60.5697"})
	if w.decision.Body["verdict"] != "APPROVE" {
		t.Fatalf("no limite exato a politica aprova: %v", w.decision.Body["reasons"])
	}
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.VerifiedOffline)
	if s := status(r, "audit_recomputed"); s != verify.OK {
		t.Errorf("audit_recomputed: %s%s", s, dump(r))
	}
}

func TestAtacanteTrocaOMotivoDaDivergencia(t *testing.T) {
	// BLOCK com status DIVERGENT, mas sem o motivo PRICE_DIVERGENCE.
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		for _, x := range b["reasons"].([]any) {
			x.(map[string]any)["code"] = "AMOUNT_INVALID"
		}
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

// A tolerancia vale pela politica DA DECISAO, nao pela primeira registrada.
func TestToleranciaVemDaPoliticaDaDecisao(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, priorPol: true})
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.VerifiedOffline)
	if s := status(r, "audit_policy"); s != verify.OK {
		t.Errorf("audit_policy: %s%s", s, dump(r))
	}
}
