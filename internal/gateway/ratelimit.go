package gateway

import (
	"math"
	"sync"
	"time"
)

// DefaultRatePerMinute e o limite por agente quando a configuracao nao diz.
const DefaultRatePerMinute = 60

// limiter e um balde de fichas por agente. Protege a cota da Coingecko (que e
// compartilhada por todos os agentes) e o tempo do lock global de decisao: um
// agente com defeito, ou malicioso, nao pode esgotar a cota dos outros.
// So agentes autenticados chegam aqui, entao o mapa tem no maximo um balde por
// agente cadastrado.
type limiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(perMinute int) *limiter {
	if perMinute <= 0 {
		perMinute = DefaultRatePerMinute
	}
	return &limiter{perMin: float64(perMinute), buckets: map[string]*bucket{}}
}

// allow gasta uma ficha. Se nao ha, devolve quanto falta para a proxima.
func (l *limiter) allow(agent string, now time.Time) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[agent]
	if b == nil {
		b = &bucket{tokens: l.perMin, last: now}
		l.buckets[agent] = b
	}
	if el := now.Sub(b.last); el > 0 {
		b.tokens = math.Min(l.perMin, b.tokens+el.Seconds()*l.perMin/60)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) * 60 / l.perMin // segundos ate haver uma ficha
	return false, time.Duration(math.Ceil(need)) * time.Second
}
