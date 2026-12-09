package verify_test

import "math/big"

// bigRat e um atalho para um *big.Rat zerado (gasto do dia nulo).
type bigRat struct{}

func (bigRat) Rat() *big.Rat { return new(big.Rat) }
