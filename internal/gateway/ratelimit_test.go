package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLimiterBalde(t *testing.T) {
	l := newLimiter(6) // 1 ficha a cada 10 s, balde de 6
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		if ok, _ := l.allow("a", t0); !ok {
			t.Fatalf("ficha %d deveria passar", i)
		}
	}
	ok, wait := l.allow("a", t0)
	if ok || wait != 10*time.Second {
		t.Fatalf("7o pedido: ok=%v espera=%v, esperado recusa e 10s", ok, wait)
	}
	if ok, _ := l.allow("b", t0); !ok {
		t.Error("outro agente nao pode ser afetado")
	}
	if ok, _ := l.allow("a", t0.Add(9*time.Second)); ok {
		t.Error("com 9 s ainda nao ha ficha")
	}
	if ok, _ := l.allow("a", t0.Add(10*time.Second)); !ok {
		t.Error("com 10 s ha uma ficha")
	}
	// Muito tempo depois o balde volta ao teto, nao acumula alem dele.
	later := t0.Add(24 * time.Hour)
	n := 0
	for ; n < 100; n++ {
		if ok, _ := l.allow("a", later); !ok {
			break
		}
	}
	if n != 6 {
		t.Errorf("balde cheio deveria dar 6 fichas, deu %d", n)
	}
}

func TestLimiterPadraoQuandoZero(t *testing.T) {
	l := newLimiter(0)
	n := 0
	for ; n < 1000; n++ {
		if ok, _ := l.allow("a", time.Unix(0, 0)); !ok {
			break
		}
	}
	if n != DefaultRatePerMinute {
		t.Errorf("padrao %d, esperado %d", n, DefaultRatePerMinute)
	}
}

func TestRateLimitHTTP(t *testing.T) {
	e := newEnv(t)
	e.h.limit = newLimiter(5)
	for i := 0; i < 5; i++ {
		if r := e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "10000000", destA)); r.code != 200 {
			t.Fatalf("pedido %d: %d %s", i, r.code, r.raw)
		}
	}
	r := e.post(t, e.tokA, reqBody("req-00000009", "10000000", destA))
	if r.code != 429 || r.body["error"] != "rate_limited" {
		t.Fatalf("esperava 429: %d %s", r.code, r.raw)
	}
	// Retry-After presente e numerico.
	rr := e.postRaw(t, e.tokA, reqBody("req-00000009", "10000000", destA))
	if got := rr.Header().Get("Retry-After"); got == "" || strings.Trim(got, "0123456789") != "" {
		t.Errorf("Retry-After %q", got)
	}
	// O recusado nao chamou a Coingecko nem gravou nada.
	if _, err := e.st.GetEvidence(t.Context(), "dec_agente-a_req-00000009"); err == nil {
		t.Error("pedido limitado nao pode virar decisao")
	}
	// Outro agente segue normal; token errado continua 401 e nao gasta ficha de ninguem.
	if r := e.post(t, e.tokB, reqBody("req-00000001", "10000000", destA)); r.code != 200 {
		t.Errorf("agente-b: %d %s", r.code, r.raw)
	}
	if r := e.post(t, "cbt_"+strings.Repeat("0", 64), reqBody("req-00000001", "1", destA)); r.code != 401 {
		t.Errorf("token errado: %d", r.code)
	}
	// Passado um minuto o agente-a volta.
	e.clk.Add(time.Minute)
	if r := e.post(t, e.tokA, reqBody("req-0000000a", "10000000", destA)); r.code != 200 {
		t.Errorf("apos 1 min: %d %s", r.code, r.raw)
	}
}
