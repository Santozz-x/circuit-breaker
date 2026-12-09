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

// Reason codes the policy stores (they mirror the policy package, copied here
// so verify does not depend on the engine it is checking).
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

// registeredAudit looks, among the registered policies, for the one with the
// decision hash and returns its audit tolerance and pinned pools. known=false
// when the policy does not require an audit (or is not registered: the
// policy_registered check already fails that).
func registeredAudit(ctx context.Context, st Store, policyHash string) (tol int64, pools map[string]any, known bool, err error) {
	recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{})
	if err != nil {
		return 0, nil, false, err
	}
	for _, pc := range recs {
		if policyHash == "" || str(m(pc.Body["policy"])["hash"]) != policyHash {
			continue
		}
		if v, ok := asInt64(pc.Body["audit_max_divergence_bps"]); ok {
			return v, m(pc.Body["audit_pools"]), true, nil
		}
		return 0, nil, false, nil
	}
	return 0, nil, false, nil
}

// checkAudit checks the second-source audit (T6.1) of a decision:
//   - the decision tolerance is the registered policy one (not what the record says);
//   - the second quote comes from the stored raw body;
//   - the divergence is recomputed from the two prices and the status matches it;
//   - APPROVE only exists with an OK audit when the policy requires it.
func (r *run) checkAudit(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	tol, pools, tolKnown, err := registeredAudit(ctx, st, str(m(b["policy"])["hash"]))
	if err != nil {
		r.add("audit_policy", Missing, "failed to list policies: %v", err)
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
			r.add("audit_policy", NA, "policy without a second-source audit")
		case verdict == "APPROVE":
			r.add("audit_policy", Fail, "the policy requires an audit and this APPROVE does not carry it")
		default:
			r.add("audit_policy", NA, "BLOCK without an audit (the primary price was never checked)")
		}
		return
	}
	if !tolKnown {
		r.add("audit_policy", Fail, "the decision carries an audit, but the registered policy does not require it")
		return
	}
	got, ok := asInt64(au["tolerance_bps"])
	if !ok || got != tol {
		r.add("audit_policy", Fail, "recorded tolerance %v bps, the registered policy one is %d bps", au["tolerance_bps"], tol)
		return
	}
	r.add("audit_policy", OK, "tolerance of %d bps equals the registered policy one", tol)

	status := str(au["status"])
	switch status {
	case "UNAVAILABLE":
		if verdict != "BLOCK" || !reasons[reasonAuditUnavailable] {
			r.add("audit_consistent", Fail, "unavailable audit without a BLOCK for %s", reasonAuditUnavailable)
			return
		}
		r.add("audit_consistent", OK, "audit unavailable and the decision was BLOCK")
		return
	case "OK", "DIVERGENT":
	default:
		r.add("audit_consistent", Fail, "unknown audit state %q", status)
		return
	}
	if verdict == "APPROVE" && status != "OK" {
		r.add("audit_consistent", Fail, "APPROVE with audit %s", status)
		return
	}
	if status == "DIVERGENT" && (verdict != "BLOCK" || !reasons[reasonPriceDivergence]) {
		r.add("audit_consistent", Fail, "divergence without a BLOCK for %s", reasonPriceDivergence)
		return
	}
	r.add("audit_consistent", OK, "audit %s consistent with the verdict %s", status, verdict)

	callID := str(au["second_call_id"])
	call, err := st.GetCall(ctx, callID)
	switch {
	case callID == "":
		r.add("audit_raw", Fail, "audit without the second-source call")
		return
	case errors.Is(err, store.ErrNotFound):
		r.add("audit_raw", Fail, "the audit points to call %s, which is not stored", callID)
		return
	case err != nil:
		r.add("audit_raw", Fail, "raw body of call %s does not match the stored hash: %v", callID, err)
		return
	}
	r.add("audit_raw", OK, "call %s: HTTP %d, %d bytes, sha256 %.12s", call.ID, call.Status, len(call.Body), call.BodySHA256)

	mint := str(m(b["asset"])["mainnet_mint"])
	// The registered policy says which source the second price must come from.
	source, pool := market.SourceOnchain, str(pools[str(m(b["asset"])["symbol"])])
	var second *market.Quote
	if pool != "" {
		source = market.SourcePool
		if str(au["second_pool"]) != pool {
			r.add("audit_matches_raw", Fail, "the second price is not from the registered pool")
			return
		}
		second, err = market.ParsePool(call, pool, mint)
	} else {
		second, err = market.ParseOnchain(call, mint)
	}
	if err != nil {
		r.add("audit_matches_raw", Fail, "the raw body does not produce the recorded second price: %v", err)
		return
	}
	if second.PriceUSD != str(au["second_price_usd"]) || str(au["second_source"]) != source {
		r.add("audit_matches_raw", Fail, "recorded second price %q (source %q), but the raw body says %q (%s)",
			str(au["second_price_usd"]), str(au["second_source"]), second.PriceUSD, source)
		return
	}
	r.add("audit_matches_raw", OK, "second price %s USD matches the raw body", second.PriceUSD)

	primary := str(m(b["valuation"])["price_usd"])
	div, err := market.DivergenceBps(primary, second.PriceUSD)
	if err != nil {
		r.add("audit_recomputed", Fail, "could not recompute the divergence: %v", err)
		return
	}
	if got := market.FormatBps(div); got != str(au["divergence_bps"]) {
		r.add("audit_recomputed", Fail, "recorded divergence %s bps, recomputed %s bps", str(au["divergence_bps"]), got)
		return
	}
	wantStatus := "OK"
	if div.Cmp(big.NewRat(tol, 1)) > 0 {
		wantStatus = "DIVERGENT"
	}
	if wantStatus != status {
		r.add("audit_recomputed", Fail, "divergence of %s bps with tolerance of %d bps indicates state %s, the record says %s",
			market.FormatBps(div), tol, wantStatus, status)
		return
	}
	r.add("audit_recomputed", OK, "%s USD x %s USD = %s bps, tolerance %d bps: %s", primary, second.PriceUSD, market.FormatBps(div), tol, status)
}
