package market

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// ErrValue: entrada invalida no calculo de valor.
var ErrValue = errors.New("market: entrada invalida para calculo de valor")

// USDValue devolve amount (em unidades minimas, ex.: lamports) vezes o preco,
// em USD, como fracao exata. Sem ponto flutuante: o limite da politica e
// comparado sobre este valor, sem arredondar.
func USDValue(amount uint64, decimals int, price string) (*big.Rat, error) {
	if decimals < 0 || decimals > 18 {
		return nil, fmt.Errorf("%w: decimals %d", ErrValue, decimals)
	}
	p, ok := new(big.Rat).SetString(price)
	if !ok || p.Sign() <= 0 {
		return nil, fmt.Errorf("%w: preco %q", ErrValue, price)
	}
	units := new(big.Rat).SetInt(new(big.Int).SetUint64(amount))
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	v := units.Quo(units, scale)
	return v.Mul(v, p), nil
}

// FormatUSD formata r com `places` casas, arredondando meio para cima. E so
// para exibicao e evidencia legivel; decisoes usam o Rat.
func FormatUSD(r *big.Rat, places int) string {
	if places < 0 {
		places = 0
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	num := new(big.Int).Mul(r.Num(), scale)
	// meio para cima, para valores nao negativos: (2*num + den) / (2*den)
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
