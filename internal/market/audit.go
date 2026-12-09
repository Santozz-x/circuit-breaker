package market

import (
	"context"
	"errors"
	"fmt"
	"math/big"
)

// Audit is the check of the primary price against a second source (T6.1). It
// only measures: the policy decides what to do with the divergence, and it can
// only tighten the verdict.
//
// There is no such thing as "no result": either a divergence was measured or
// there is an Err.
type Audit struct {
	Second        *Quote   // price from the second source; nil when the query failed
	DivergenceBps *big.Rat // |primary - second| / primary, in basis points; nil when Err != nil
	Err           error
}

// ErrAudit marks a failed check (the second source did not answer, does not
// cover the asset or returned something unusable).
var ErrAudit = errors.New("market: price audit unavailable")

// AuditPrice queries the second source and measures the divergence against the
// primary price. The second source is the price of the given pool; without a
// pool, the aggregated onchain price of the mint (which was measured to freeze
// for many minutes, see docs/COINGECKO.md). The primary source is /simple; if
// the primary is already an onchain one, there is no independent second source
// and the result is an error.
func AuditPrice(ctx context.Context, g Getter, a Asset, primary *Quote, pool string) *Audit {
	au := &Audit{}
	if primary == nil {
		au.Err = fmt.Errorf("%w: no primary price", ErrAudit)
		return au
	}
	if primary.Source != SourceSimple {
		au.Err = fmt.Errorf("%w: the primary price must come from /simple", ErrAudit)
		return au
	}
	var second *Quote
	var err error
	if pool != "" {
		second, err = PoolPrice(ctx, g, a, pool)
	} else {
		second, err = OnchainPrice(ctx, g, a)
	}
	if err != nil {
		au.Err = fmt.Errorf("%w: %w", ErrAudit, err)
		return au
	}
	au.Second = second
	div, err := DivergenceBps(primary.PriceUSD, second.PriceUSD)
	if err != nil {
		au.Err = fmt.Errorf("%w: %v", ErrAudit, err)
		au.DivergenceBps = nil
		return au
	}
	au.DivergenceBps = div
	return au
}

// DivergenceBps returns |primary - second| / primary in basis points (1 bp =
// 0.01%), as an exact fraction. The primary price is the base; zero has no base.
func DivergenceBps(primary, second string) (*big.Rat, error) {
	p, ok := new(big.Rat).SetString(primary)
	if !ok {
		return nil, errors.New("primary price unreadable")
	}
	s, ok := new(big.Rat).SetString(second)
	if !ok {
		return nil, errors.New("second price unreadable")
	}
	if p.Sign() <= 0 {
		return nil, errors.New("primary price not positive")
	}
	if s.Sign() <= 0 {
		return nil, errors.New("second price not positive")
	}
	d := new(big.Rat).Sub(p, s)
	d.Abs(d)
	d.Quo(d, p)
	return d.Mul(d, big.NewRat(10000, 1)), nil
}

// FormatBps writes the divergence with 2 decimal places, truncating. This text
// is only for reading and for the evidence: the comparison with the tolerance
// uses the exact fraction, so a value that shows up as 50.00 may have been
// refused for being 50.004.
func FormatBps(r *big.Rat) string {
	if r == nil {
		return ""
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(100, 1))
	n := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	s := n.String()
	for len(s) < 3 {
		s = "0" + s
	}
	return s[:len(s)-2] + "." + s[len(s)-2:]
}
