package verify_test

import "math/big"

// bigRat is a shortcut for a zeroed *big.Rat (zero daily spend).
type bigRat struct{}

func (bigRat) Rat() *big.Rat { return new(big.Rat) }
