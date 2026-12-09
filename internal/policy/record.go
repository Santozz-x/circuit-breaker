package policy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

// Tipos de registro de evidencia produzidos aqui.
const (
	TypeDecision     = "decision"
	TypePolicyChange = "policy_change"
)

// Body devolve o corpo do registro de evidencia da decisao: so strings,
// inteiros, booleanos, listas e mapas (sem float). Rotula as duas redes.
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

// Record sela a decisao como registro de evidencia. Uma decisao BLOCK tambem
// vira registro: recusar sem deixar rastro seria falha silenciosa.
func (d *Decision) Record(id, prevHash string) (*evidence.Record, error) {
	return evidence.New(id, TypeDecision, d.DecidedAt, prevHash, d.Body())
}

// Ledger e o que Register precisa do armazenamento.
type Ledger interface {
	LastEvidenceOfType(ctx context.Context, typ string) (*evidence.Record, error)
	AppendEvidence(ctx context.Context, r *evidence.Record) error
}

// Register garante que a politica em uso esta registrada: se o hash difere do
// ultimo registrado, grava um policy_change ligando o anterior ao novo. Devolve
// true quando gravou. Chamar a cada subida.
func Register(ctx context.Context, l Ledger, p *Policy, id string, now time.Time) (bool, error) {
	prev := ""
	last, err := l.LastEvidenceOfType(ctx, TypePolicyChange)
	switch {
	case err == nil:
		pol, _ := last.Body["policy"].(map[string]any)
		prev, _ = pol["hash"].(string)
	case errors.Is(err, store.ErrNotFound):
	default:
		return false, fmt.Errorf("policy: ler ultimo registro: %w", err)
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
		// A tolerancia fica no registro da politica para o verify conferir
		// que a decisao usou a que foi registrada.
		body["audit_max_divergence_bps"] = int64(p.Audit.MaxDivergenceBps)
	}
	rec, err := evidence.New(id, TypePolicyChange, now, "", body)
	if err != nil {
		return false, err
	}
	if err := l.AppendEvidence(ctx, rec); err != nil {
		return false, err
	}
	return true, nil
}
