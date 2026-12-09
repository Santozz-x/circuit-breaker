package market

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// ErrValue: invalid input to the value computation.
var ErrValue = errors.New("market: invalid input for value computation")

// USDValue returns amount (in minimum units, e.g. lamports) times the price,
// in USD, as an exact fraction. No floating point: the policy limit is
// compared against this value, without rounding.
func USDValue(amount uint64, decimals int, price string) (*big.Rat, error) {
	if decimals < 0 || decimals > 18 {
		return nil, fmt.Errorf("%w: decimals %d", ErrValue, decimals)
	}
	p, ok := new(big.Rat).SetString(price)
	if !ok || p.Sign() <= 0 {
		return nil, fmt.Errorf("%w: price %q", ErrValue, price)
	}
	units := new(big.Rat).SetInt(new(big.Int).SetUint64(amount))
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	v := units.Quo(units, scale)
	return v.Mul(v, p), nil
}

// FormatUSD formats r with `places` decimal places, rounding half up. It is
// only for display and readable evidence; decisions use the Rat.
func FormatUSD(r *big.Rat, places int) string {
	if places < 0 {
		places = 0
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	num := new(big.Int).Mul(r.Num(), scale)
	// half up, for non-negative values: (2*num + den) / (2*den)
	two := big.NewInt(2)
	num.Mul(num, two)
	num.Add(num, r.Denom())
	den := new(big.Int).Mul(r.Denom(), two)
	q := num.Quo(num, den)
	s := q.String()
	if places == 0 {
		return s
	}
	if len(s) <= places {
		s = strings.Repeat("0", places-len(s)+1) + s
	}
	return s[:len(s)-places] + "." + s[len(s)-places:]
}
