package policy

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/market"
)

// Second-source audit states (T6.1), as recorded in the evidence.
const (
	AuditOK          = "OK"
	AuditDivergent   = "DIVERGENT"
	AuditUnavailable = "UNAVAILABLE"
)

// Verdict is the policy result. REVIEW arrives in T3.6.
type Verdict string

const (
	Approve Verdict = "APPROVE"
	Block   Verdict = "BLOCK"
)

// Stable reason codes (they go into the evidence; do not rename).
const (
	CodePolicyUnavailable   = "POLICY_UNAVAILABLE"
	CodeInternalError       = "INTERNAL_ERROR"
	CodeAmountInvalid       = "AMOUNT_INVALID"
	CodeAssetNotAllowed     = "ASSET_NOT_ALLOWED"
	CodeDestinationInvalid  = "DESTINATION_INVALID"
	CodeDestinationNotAllow = "DESTINATION_NOT_ALLOWED"
	CodeDataUnavailable     = "DATA_UNAVAILABLE"
	CodeQuoteMismatch       = "QUOTE_MINT_MISMATCH"
	CodeLimitPerOperation   = "LIMIT_PER_OPERATION_EXCEEDED"
	CodeLimitDaily          = "LIMIT_DAILY_EXCEEDED"
	CodeSpendUnknown        = "SPEND_UNKNOWN"
	CodeAuditUnavailable    = "AUDIT_UNAVAILABLE"
	CodePriceDivergence     = "PRICE_DIVERGENCE"
	CodeAnalystBlock        = "ANALYST_BLOCK"
	CodeAnalystInvalid      = "ANALYST_INVALID"
	CodeAnalystUnavailable  = "ANALYST_UNAVAILABLE"
	// NO_COVERAGE, STALE_DATA, MISSING_TIMESTAMP and FUTURE_TIMESTAMP come from
	// the market package.
)

// maxSafeAmount keeps the value within what the evidence can store
// (safe integer 2^53-1).
const maxSafeAmount = 1<<53 - 1

// Reason is a refusal reason.
type Reason struct {
	Code   string
	Detail string
}

// Intent is the already normalized intent (the T3.1 API produces it). Amount
// is in minimum units of the asset.
type Intent struct {
	RequestID   string
	Agent       string
	Symbol      string
	Amount      uint64
	Destination string
}

// Inputs gathers everything the decision uses. Failures come in as errors
// (QuoteErr, SpentErr), never as silent absence: absence is failure.
type Inputs struct {
	Intent        Intent
	Asset         market.Asset
	Quote         *market.Quote
	QuoteErr      error
	DailySpentUSD *big.Rat // already spent/approved in the daily window
	SpentErr      error
	// Audit is the second-source check; it only counts if the policy requires
	// it. Nil with the audit required is a failure, never "no restriction".
	Audit *market.Audit
	// Analyst is the LLM review; it only counts if the policy requires it and
	// every other rule passed. Nil with the review required is a failure.
	Analyst *analyst.Outcome
	// Breaker is the market reading of the asset; it only counts if the policy
	// has the breaker, and then nil is a failure.
	Breaker *breaker.Status
	Now     time.Time
}

// Decision is the full result, with what is needed to record evidence.
type Decision struct {
	Verdict   Verdict
	Reasons   []Reason
	Inputs    Inputs
	ValueUSD  *big.Rat // nil when valuation was not possible
	DecidedAt time.Time
	ExpiresAt *time.Time // only on APPROVE

	PolicyName    string
	PolicyVersion int
	PolicyHash    string

	// Audit (T6.1): empty when the policy does not require it or the primary
	// price cannot be used.
	AuditStatus        string
	AuditToleranceBps  int64
	AuditDivergenceBps *big.Rat // recomputed here, never copied from the caller

	// AnalystEvaluated is true when the policy required the review and every
	// other rule had passed, so the analyst outcome decided something.
	AnalystEvaluated bool

	// BreakerEvaluated is true when the policy has the breaker and the asset is allowed.
	BreakerEvaluated bool
	BreakerReading   *breaker.Reading
}

// Evaluate applies the policy. Fail closed: the verdict is only APPROVE if
// every rule passed explicitly. Nil, an error, missing data or a panic become
// BLOCK with a reason.
func (p *Policy) Evaluate(in Inputs) Decision { return p.eval(in, true) }

// EvaluateBase applies every rule except the analyst step. The gateway uses it
// to decide whether the analyst is worth calling and to build what it is shown.
func (p *Policy) EvaluateBase(in Inputs) Decision { return p.eval(in, false) }

func (p *Policy) eval(in Inputs, withAnalyst bool) (d Decision) {
	d = Decision{Inputs: in, DecidedAt: in.Now.UTC()}
	if p == nil {
		d.Verdict = Block
		d.Reasons = []Reason{{CodePolicyUnavailable, "policy missing"}}
		return d
	}
	d.PolicyName, d.PolicyVersion, d.PolicyHash = p.Name, p.Version, p.hash
	defer func() {
		if r := recover(); r != nil {
			d.Verdict = Block
			d.ValueUSD = nil
			d.ExpiresAt = nil
			d.Reasons = append(d.Reasons, Reason{CodeInternalError, cleanDetail(fmt.Sprintf("internal failure during evaluation: %v", r))})
		}
	}()
	p.evaluate(&d, withAnalyst)
	if len(d.Reasons) == 0 {
		d.Verdict = Approve
		exp := d.DecidedAt.Add(p.validity)
		d.ExpiresAt = &exp
	} else {
		d.Verdict = Block
	}
	return d
}

func (p *Policy) evaluate(d *Decision, withAnalyst bool) {
	in := d.Inputs
	add := func(code, format string, a ...any) {
		d.Reasons = append(d.Reasons, Reason{code, cleanDetail(fmt.Sprintf(format, a...))})
	}

	// 1. Intent.
	if in.Intent.Amount == 0 {
		add(CodeAmountInvalid, "zero amount")
	} else if in.Intent.Amount > maxSafeAmount {
		add(CodeAmountInvalid, "amount above %d minimum units", int64(maxSafeAmount))
	}
	if !market.ValidPubkey(in.Intent.Destination) {
		add(CodeDestinationInvalid, "destination is not a Solana public key")
	} else if !p.destSet[in.Intent.Destination] {
		add(CodeDestinationNotAllow, "destination outside the policy allowlist")
	}
	if !p.assetSet[in.Intent.Symbol] {
		add(CodeAssetNotAllowed, "asset %q outside the policy allowlist", in.Intent.Symbol)
	}
	if p.assetSet[in.Intent.Symbol] && in.Asset.Symbol != in.Intent.Symbol {
		add(CodeAssetNotAllowed, "resolved asset (%q) differs from the requested one (%q)", in.Asset.Symbol, in.Intent.Symbol)
	}

	// 2. Price data: absence or an error is a failure, never "no restriction".
	usable := false
	switch {
	case in.QuoteErr != nil && errors.Is(in.QuoteErr, market.ErrNoCoverage):
		add(market.ReasonNoCoverage, "no price for the asset on Coingecko")
	case in.QuoteErr != nil:
		add(CodeDataUnavailable, "failed to obtain the price: %v", in.QuoteErr)
	case in.Quote == nil:
		add(CodeDataUnavailable, "price missing")
	case in.Quote.MainnetMint != in.Asset.MainnetMint:
		add(CodeQuoteMismatch, "price belongs to another mint (%s)", in.Quote.MainnetMint)
	default:
		usable = true
		if v := p.fresh.Check(in.Quote, in.Now); v != nil {
			add(v.Code, "%s", v.Detail)
		}
	}

	// 2b. Second source: it can only tighten. Divergence or unavailability block.
	if usable && p.auditTol != nil {
		p.evaluateAudit(d, add)
	}

	// 3. Value and limits, over the price we have.
	if usable && in.Intent.Amount > 0 && in.Intent.Amount <= maxSafeAmount {
		value, err := market.USDValue(in.Intent.Amount, in.Asset.Decimals, in.Quote.PriceUSD)
		if err != nil {
			add(CodeDataUnavailable, "could not value: %v", err)
		} else {
			d.ValueUSD = value
			if value.Cmp(p.perOp) > 0 {
				add(CodeLimitPerOperation, "value %s USD above the per-operation limit %s USD",
					market.FormatUSD(value, 6), market.FormatUSD(p.perOp, 6))
			}
			switch {
			case in.SpentErr != nil:
				add(CodeSpendUnknown, "failed to obtain the daily spend: %v", in.SpentErr)
			case in.DailySpentUSD == nil || in.DailySpentUSD.Sign() < 0:
				add(CodeSpendUnknown, "daily spend unknown")
			default:
				total := new(big.Rat).Add(in.DailySpentUSD, value)
				if total.Cmp(p.daily) > 0 {
					add(CodeLimitDaily, "daily spend would be %s USD, limit %s USD",
						market.FormatUSD(total, 6), market.FormatUSD(p.daily, 6))
				}
			}
		}
	} else if in.SpentErr != nil || in.DailySpentUSD == nil {
		add(CodeSpendUnknown, "daily spend unknown")
	}

	// 3b. Circuit breaker of the asset.
	if p.rules != nil && p.assetSet[in.Intent.Symbol] {
		p.evaluateBreaker(d, add)
	}

	// 4. Analyst: last, and only over a decision everything else approved. It
	// adds a reason or nothing; there is no path that removes one.
	if withAnalyst && p.analystReq && len(d.Reasons) == 0 {
		p.evaluateAnalyst(d, add)
	}
}

// evaluateAnalyst passes only on an outcome that is OK, consistent and without
// objection. Any other value, including one this code does not know, blocks.
func (p *Policy) evaluateAnalyst(d *Decision, add func(code, format string, a ...any)) {
	d.AnalystEvaluated = true
	o := d.Inputs.Analyst
	switch {
	case o == nil:
		add(CodeAnalystUnavailable, "analyst review was not run")
	case o.Status == analyst.StatusUnavailable:
		add(CodeAnalystUnavailable, "analyst unavailable: %v", o.Err)
	case o.Status == analyst.StatusInvalid:
		add(CodeAnalystInvalid, "analyst output rejected: %v", o.Err)
	case o.Status != analyst.StatusOK || o.Report == nil || o.Report.Verdict != o.Verdict:
		add(CodeAnalystInvalid, "analyst outcome inconsistent (status %q)", o.Status)
	case o.Verdict == analyst.VerdictBlock:
		add(CodeAnalystBlock, "analyst objected: %s", o.Report.Summary)
	case o.Verdict == analyst.VerdictNoObjection:
	default:
		add(CodeAnalystInvalid, "analyst verdict %q unknown", o.Verdict)
	}
}

// evaluateAudit checks the primary price against the second source. The
// divergence is recomputed from the two prices: the number the caller brought
// is not used.
func (p *Policy) evaluateAudit(d *Decision, add func(code, format string, a ...any)) {
	in := d.Inputs
	d.AuditToleranceBps = int64(p.Audit.MaxDivergenceBps)
	unavailable := func(format string, a ...any) {
		d.AuditStatus = AuditUnavailable
		add(CodeAuditUnavailable, format, a...)
	}
	au := in.Audit
	switch {
	case au == nil:
		unavailable("second-source audit was not run")
		return
	case au.Err != nil:
		unavailable("second source unavailable: %v", au.Err)
		return
	case au.Second == nil:
		unavailable("second source has no price")
		return
	case au.Second.MainnetMint != in.Asset.MainnetMint:
		unavailable("second source belongs to another mint (%s)", au.Second.MainnetMint)
		return
	case au.Second.Source == in.Quote.Source:
		unavailable("second source is not independent of the primary one (%s)", au.Second.Source)
		return
	case p.Audit.Pools[in.Intent.Symbol] != "" && (au.Second.Source != market.SourcePool || au.Second.Pool != p.Audit.Pools[in.Intent.Symbol]):
		unavailable("second source is not the pinned pool of the asset")
		return
	}
	div, err := market.DivergenceBps(in.Quote.PriceUSD, au.Second.PriceUSD)
	if err != nil {
		unavailable("could not measure the divergence: %v", err)
		return
	}
	d.AuditDivergenceBps = div
	if div.Cmp(p.auditTol) > 0 {
		d.AuditStatus = AuditDivergent
		add(CodePriceDivergence, "divergence %s bps between %s (%s) and %s (%s), tolerance %d bps",
			market.FormatBps(div), in.Quote.Source, in.Quote.PriceUSD, au.Second.Source, au.Second.PriceUSD, p.Audit.MaxDivergenceBps)
		return
	}
	d.AuditStatus = AuditOK
}

// Authorized says whether the decision is still valid to execute at `now`.
// The executor calls this right before signing. A decision that is not
// APPROVE, has no validity or has expired never authorizes.
func (d *Decision) Authorized(now time.Time) bool {
	if d == nil || d.Verdict != Approve || d.ExpiresAt == nil {
		return false
	}
	return !now.After(*d.ExpiresAt) && !now.Before(d.DecidedAt)
}

// cleanDetail guarantees valid, short UTF-8 text: the detail may carry
// external error text, and invalid UTF-8 would prevent storing the evidence.
func cleanDetail(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
