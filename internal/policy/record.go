package policy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

// Evidence record types produced here.
const (
	TypeDecision     = "decision"
	TypePolicyChange = "policy_change"
)

// Body returns the body of the decision evidence record: only strings,
// integers, booleans, lists and maps (no float). It labels both networks.
func (d *Decision) Body() map[string]any {
	reasons := make([]any, 0, len(d.Reasons))
	for _, r := range d.Reasons {
		reasons = append(reasons, map[string]any{"code": r.Code, "detail": r.Detail})
	}
	in := d.Inputs
	body := map[string]any{
		"verdict": string(d.Verdict),
		"reasons": reasons,
		"intent": map[string]any{
			"request_id":        in.Intent.RequestID,
			"agent":             in.Intent.Agent,
			"asset":             in.Intent.Symbol,
			"amount_base_units": int64(minU64(in.Intent.Amount, maxSafeAmount)),
			"destination":       in.Intent.Destination,
		},
		"asset": map[string]any{
			"symbol":            in.Asset.Symbol,
			"decimals":          int64(in.Asset.Decimals),
			"devnet_mint":       in.Asset.DevnetMint,
			"mainnet_mint":      in.Asset.MainnetMint,
			"execution_network": "devnet",
			"valuation_network": "mainnet",
		},
		"policy": map[string]any{
			"name":    d.PolicyName,
			"version": int64(d.PolicyVersion),
			"hash":    d.PolicyHash,
		},
		"decided_at": d.DecidedAt.UTC().Format(timeLayout),
	}
	if d.ExpiresAt != nil {
		body["expires_at"] = d.ExpiresAt.UTC().Format(timeLayout)
	}
	if q := in.Quote; q != nil {
		val := map[string]any{
			"price_usd":     q.PriceUSD,
			"price_source":  q.Source,
			"quote_call_id": q.CallID,
			"observed_at":   q.ObservedAt.UTC().Format(timeLayout),
		}
		if q.SourceTime != nil {
			val["source_time"] = q.SourceTime.UTC().Format(timeLayout)
		}
		if d.ValueUSD != nil {
			val["value_usd"] = market.FormatUSD(d.ValueUSD, 6)
		}
		body["valuation"] = val
	}
	if d.AuditStatus != "" {
		au := map[string]any{"status": d.AuditStatus, "tolerance_bps": d.AuditToleranceBps}
		if a := in.Audit; a != nil {
			if a.Second != nil {
				au["second_source"] = a.Second.Source
				au["second_price_usd"] = a.Second.PriceUSD
				au["second_call_id"] = a.Second.CallID
				if a.Second.Pool != "" {
					au["second_pool"] = a.Second.Pool
				}
				au["second_observed_at"] = a.Second.ObservedAt.UTC().Format(timeLayout)
			}
			if a.Err != nil {
				au["error"] = cleanDetail(a.Err.Error())
			}
		}
		if d.AuditDivergenceBps != nil {
			au["divergence_bps"] = market.FormatBps(d.AuditDivergenceBps)
		}
		body["audit"] = au
	}
	if d.AnalystEvaluated {
		an := map[string]any{"status": analyst.StatusUnavailable, "prompt_version": analyst.PromptVersion}
		if o := in.Analyst; o != nil {
			an["status"] = o.Status
			if o.Model != "" {
				an["model"] = o.Model
			}
			if o.FactsSHA256 != "" {
				an["facts_sha256"] = o.FactsSHA256
			}
			if o.Output != "" {
				an["output"] = o.Output
			}
			if o.Status == analyst.StatusOK {
				an["verdict"] = o.Verdict
			}
			if o.Err != nil {
				an["error"] = cleanDetail(o.Err.Error())
			}
		}
		body["analyst"] = an
	}
	if d.BreakerEvaluated {
		b := map[string]any{}
		if st := in.Breaker; st != nil {
			b = breaker.Signals(st.Observation, d.BreakerReading, st.ReserveRef)
			if st.State != "" {
				b["state"] = st.State
			}
			if st.Err != nil {
				b["error"] = cleanDetail(st.Err.Error())
			}
		}
		anomalies := []any{}
		if d.BreakerReading != nil {
			for _, c := range d.BreakerReading.Codes() {
				anomalies = append(anomalies, c)
			}
		}
		b["anomalies"] = anomalies
		body["breaker"] = b
	}
	if in.DailySpentUSD != nil {
		body["daily_spent_usd"] = market.FormatUSD(in.DailySpentUSD, 6)
	}
	return body
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// Record seals the decision as an evidence record. A BLOCK decision becomes a
// record too: refusing without leaving a trace would be a silent failure.
func (d *Decision) Record(id, prevHash string) (*evidence.Record, error) {
	return evidence.New(id, TypeDecision, d.DecidedAt, prevHash, d.Body())
}

// Ledger is what Register needs from storage.
type Ledger interface {
	LastEvidenceOfType(ctx context.Context, typ string) (*evidence.Record, error)
	AppendEvidence(ctx context.Context, r *evidence.Record) error
}

// Register makes sure the policy in use is registered: if the hash differs
// from the last registered one, it stores a policy_change linking the previous
// one to the new one. It returns true when it stored. Call it on every start.
func Register(ctx context.Context, l Ledger, p *Policy, id string, now time.Time) (bool, error) {
	prev := ""
	last, err := l.LastEvidenceOfType(ctx, TypePolicyChange)
	switch {
	case err == nil:
		pol, _ := last.Body["policy"].(map[string]any)
		prev, _ = pol["hash"].(string)
	case errors.Is(err, store.ErrNotFound):
	default:
		return false, fmt.Errorf("policy: reading the last record: %w", err)
	}
	if prev == p.hash {
		return false, nil
	}
	body := map[string]any{
		"policy": map[string]any{
			"name": p.Name, "version": int64(p.Version), "hash": p.hash,
		},
		"previous_policy_hash": prev,
	}
	if p.auditTol != nil {
		// The tolerance stays in the policy record so verify can check that the
		// decision used the registered one.
		body["audit_max_divergence_bps"] = int64(p.Audit.MaxDivergenceBps)
		if len(p.Audit.Pools) > 0 {
			body["audit_pools"] = p.poolsAsAny()
		}
	}
	if p.analystReq {
		// Same for the analyst: verify checks the decision against the registered rule.
		body["analyst_required"] = true
	}
	if p.rules != nil {
		// verify recomputes the signals against the registered thresholds.
		body["breaker_rules"] = p.rules.Map()
	}
	appendAs := func(id string) error {
		rec, err := evidence.New(id, TypePolicyChange, now, "", body)
		if err != nil {
			return err
		}
		return l.AppendEvidence(ctx, rec)
	}
	err = appendAs(id)
	// Going back to a policy that was registered before is a new change, and the
	// caller's id may already name the first one. The store is insert-only, so
	// this change gets an id of its own.
	if errors.Is(err, store.ErrDuplicate) {
		err = appendAs(fmt.Sprintf("%s_%d", id, now.UnixNano()))
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
