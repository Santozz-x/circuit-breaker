package market

import (
	"fmt"
	"time"
)

// Violation e um motivo estavel de recusa por frescor.
type Violation struct {
	Code   string        // STALE_DATA, MISSING_TIMESTAMP ou FUTURE_TIMESTAMP
	Age    time.Duration // idade medida (zero quando nao ha instante)
	Max    time.Duration
	Detail string
}

func (v *Violation) Error() string { return fmt.Sprintf("%s: %s", v.Code, v.Detail) }

// Freshness e a regra de frescor de UM tipo de dado. A politica define uma
// por tipo (preco spot, candle etc.); aqui so se aplica a regra.
type Freshness struct {
	MaxAge        time.Duration // idade maxima aceita (inclusive)
	MaxFutureSkew time.Duration // tolerancia para relogio da fonte adiantado
}

// Check mede a idade pelo instante que a FONTE informou. Dado sem instante da
// fonte nunca e tratado como fresco: o instante em que nos recebemos a
// resposta so prova que a chamada foi recente, nao que o preco e. Devolve nil
// quando esta fresco.
func (f Freshness) Check(q *Quote, now time.Time) *Violation {
	if q.SourceTime == nil {
		return &Violation{Code: ReasonMissingTimestamp, Max: f.MaxAge,
			Detail: fmt.Sprintf("fonte %s nao informa o instante do dado", q.Source)}
	}
	age := now.Sub(*q.SourceTime)
	if age < -f.MaxFutureSkew {
		return &Violation{Code: ReasonFutureTimestamp, Age: age, Max: f.MaxAge,
			Detail: fmt.Sprintf("instante da fonte %s a frente do relogio local", (-age).Round(time.Second))}
	}
	if age > f.MaxAge {
		return &Violation{Code: ReasonStaleData, Age: age, Max: f.MaxAge,
			Detail: fmt.Sprintf("dado com %s, maximo %s", age.Round(time.Second), f.MaxAge)}
	}
	return nil
}
