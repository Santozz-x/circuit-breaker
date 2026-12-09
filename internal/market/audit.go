package market

import (
	"context"
	"errors"
	"fmt"
	"math/big"
)

// Audit e a conferencia do preco principal por uma segunda fonte (T6.1). Ele
// so mede: quem decide o que fazer com a divergencia e a politica, que pode
// apenas apertar o veredito.
//
// Ausencia de resultado nao existe: ou ha divergencia medida, ou ha Err.
type Audit struct {
	Second        *Quote   // preco da segunda fonte; nil quando a consulta falhou
	DivergenceBps *big.Rat // |principal - segundo| / principal, em pontos-base; nil quando Err != nil
	Err           error
}

// ErrAudit marca falha da conferencia (a segunda fonte nao respondeu, nao cobre
// o ativo ou devolveu algo inutilizavel).
var ErrAudit = errors.New("market: auditoria do preco indisponivel")

// AuditPrice consulta a segunda fonte (preco onchain do mesmo mint) e mede a
// divergencia contra o preco principal. A fonte principal e o /simple; se o
// principal ja for o onchain, nao ha segunda fonte independente e o resultado e
// erro.
func AuditPrice(ctx context.Context, g Getter, a Asset, primary *Quote) *Audit {
	au := &Audit{}
	if primary == nil {
		au.Err = fmt.Errorf("%w: sem preco principal", ErrAudit)
		return au
	}
	if primary.Source != SourceSimple {
		au.Err = fmt.Errorf("%w: o preco principal deve vir do /simple", ErrAudit)
		return au
	}
	second, err := OnchainPrice(ctx, g, a)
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

// DivergenceBps devolve |primary - second| / primary em pontos-base (1 bp =
// 0,01%), em fracao exata. O preco principal e a base; zero nao tem base.
func DivergenceBps(primary, second string) (*big.Rat, error) {
	p, ok := new(big.Rat).SetString(primary)
	if !ok {
		return nil, errors.New("preco principal ilegivel")
	}
	s, ok := new(big.Rat).SetString(second)
	if !ok {
		return nil, errors.New("segundo preco ilegivel")
	}
	if p.Sign() <= 0 {
		return nil, errors.New("preco principal nao positivo")
	}
	if s.Sign() <= 0 {
		return nil, errors.New("segundo preco nao positivo")
	}
	d := new(big.Rat).Sub(p, s)
	d.Abs(d)
	d.Quo(d, p)
	return d.Mul(d, big.NewRat(10000, 1)), nil
}

// FormatBps escreve a divergencia com 2 casas, truncando. Este texto e so para
// leitura e para a evidencia: a comparacao com a tolerancia usa a fracao exata,
// entao um valor que aparece como 50.00 pode ter sido recusado por 50.004.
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
