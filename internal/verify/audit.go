package verify

import (
	"context"
	"errors"
	"math/big"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

// Codigos de motivo que a politica grava (espelham o pacote policy, copiados
// aqui para o verify nao depender do motor que ele esta conferindo).
const (
	reasonAuditUnavailable = "AUDIT_UNAVAILABLE"
	reasonPriceDivergence  = "PRICE_DIVERGENCE"
)

func asInt64(v any) (int64, bool) {
	n, ok := v.(interface{ Int64() (int64, error) })
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// registeredAuditTolerance procura, entre as politicas registradas, a que tem o
// hash da decisao e devolve a tolerancia de auditoria dela. known=false quando
// a politica nao exige auditoria (ou nao esta registrada: isso a checagem
// policy_registered ja reprova).
func registeredAuditTolerance(ctx context.Context, st Store, policyHash string) (tol int64, known bool, err error) {
	recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{})
	if err != nil {
		return 0, false, err
	}
	for _, pc := range recs {
		if policyHash == "" || str(m(pc.Body["policy"])["hash"]) != policyHash {
			continue
		}
		if v, ok := asInt64(pc.Body["audit_max_divergence_bps"]); ok {
			return v, true, nil
		}
		return 0, false, nil
	}
	return 0, false, nil
}

// checkAudit confere a auditoria por segunda fonte (T6.1) de uma decisao:
//   - a tolerancia da decisao e a da politica registrada (nao a que o registro diz);
//   - a segunda cotacao sai do corpo bruto guardado;
//   - a divergencia e recalculada dos dois precos e o status bate com ela;
//   - APPROVE so existe com auditoria OK quando a politica a exige.
func (r *run) checkAudit(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	tol, tolKnown, err := registeredAuditTolerance(ctx, st, str(m(b["policy"])["hash"]))
	if err != nil {
		r.add("audit_policy", Missing, "falha ao listar politicas: %v", err)
		return
	}
	au := m(b["audit"])
	reasons := map[string]bool{}
	if rs, ok := b["reasons"].([]any); ok {
		for _, x := range rs {
			reasons[str(m(x)["code"])] = true
		}
	}

	if au == nil {
		switch {
		case !tolKnown:
			r.add("audit_policy", NA, "politica sem auditoria por segunda fonte")
		case verdict == "APPROVE":
			r.add("audit_policy", Fail, "a politica exige auditoria e esta APPROVE nao a traz")
		default:
			r.add("audit_policy", NA, "BLOCK sem auditoria (o preco principal nao chegou a ser conferido)")
		}
		return
	}
	if !tolKnown {
		r.add("audit_policy", Fail, "a decisao traz auditoria, mas a politica registrada nao a exige")
		return
	}
	got, ok := asInt64(au["tolerance_bps"])
	if !ok || got != tol {
		r.add("audit_policy", Fail, "tolerancia gravada %v bps, a da politica registrada e %d bps", au["tolerance_bps"], tol)
		return
	}
	r.add("audit_policy", OK, "tolerancia de %d bps igual a da politica registrada", tol)

	status := str(au["status"])
	switch status {
	case "UNAVAILABLE":
		if verdict != "BLOCK" || !reasons[reasonAuditUnavailable] {
			r.add("audit_consistent", Fail, "auditoria indisponivel sem BLOCK por %s", reasonAuditUnavailable)
			return
		}
		r.add("audit_consistent", OK, "auditoria indisponivel e a decisao foi BLOCK")
		return
	case "OK", "DIVERGENT":
	default:
		r.add("audit_consistent", Fail, "estado de auditoria desconhecido %q", status)
		return
	}
	if verdict == "APPROVE" && status != "OK" {
		r.add("audit_consistent", Fail, "APPROVE com auditoria %s", status)
		return
	}
	if status == "DIVERGENT" && (verdict != "BLOCK" || !reasons[reasonPriceDivergence]) {
		r.add("audit_consistent", Fail, "divergencia sem BLOCK por %s", reasonPriceDivergence)
		return
	}
	r.add("audit_consistent", OK, "auditoria %s coerente com o veredito %s", status, verdict)

	callID := str(au["second_call_id"])
	call, err := st.GetCall(ctx, callID)
	switch {
	case callID == "":
		r.add("audit_raw", Fail, "auditoria sem a chamada da segunda fonte")
		return
	case errors.Is(err, store.ErrNotFound):
		r.add("audit_raw", Fail, "a auditoria aponta para a chamada %s, que nao esta guardada", callID)
		return
	case err != nil:
		r.add("audit_raw", Fail, "corpo bruto da chamada %s nao confere com o hash guardado: %v", callID, err)
		return
	}
	r.add("audit_raw", OK, "chamada %s: HTTP %d, %d bytes, sha256 %.12s", call.ID, call.Status, len(call.Body), call.BodySHA256)

	mint := str(m(b["asset"])["mainnet_mint"])
	second, err := market.ParseOnchain(call, mint)
	if err != nil {
		r.add("audit_matches_raw", Fail, "o corpo bruto nao produz o segundo preco registrado: %v", err)
		return
	}
	if second.PriceUSD != str(au["second_price_usd"]) || str(au["second_source"]) != market.SourceOnchain {
		r.add("audit_matches_raw", Fail, "segundo preco registrado %q (fonte %q), mas o corpo bruto diz %q (%s)",
			str(au["second_price_usd"]), str(au["second_source"]), second.PriceUSD, market.SourceOnchain)
		return
	}
	r.add("audit_matches_raw", OK, "segundo preco %s USD confere com o corpo bruto", second.PriceUSD)

	primary := str(m(b["valuation"])["price_usd"])
	div, err := market.DivergenceBps(primary, second.PriceUSD)
	if err != nil {
		r.add("audit_recomputed", Fail, "nao foi possivel recalcular a divergencia: %v", err)
		return
	}
	if got := market.FormatBps(div); got != str(au["divergence_bps"]) {
		r.add("audit_recomputed", Fail, "divergencia registrada %s bps, recalculada %s bps", str(au["divergence_bps"]), got)
		return
	}
	wantStatus := "OK"
	if div.Cmp(big.NewRat(tol, 1)) > 0 {
		wantStatus = "DIVERGENT"
	}
	if wantStatus != status {
		r.add("audit_recomputed", Fail, "divergencia de %s bps com tolerancia de %d bps indica o estado %s, o registro diz %s",
			market.FormatBps(div), tol, wantStatus, status)
		return
	}
	r.add("audit_recomputed", OK, "%s USD x %s USD = %s bps, tolerancia %d bps: %s", primary, second.PriceUSD, market.FormatBps(div), tol, status)
}
