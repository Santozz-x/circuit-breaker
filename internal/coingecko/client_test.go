package coingecko

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Chave falsa so para os testes; nao e uma chave real.
const fakeKey = "CG-TESTE-nao-e-uma-chave-real"

type memRecorder struct {
	mu   sync.Mutex
	recs []CallRecord
	fail error
}

func (m *memRecorder) RecordCall(_ context.Context, r CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	m.recs = append(m.recs, r)
	return nil
}

type sleeps struct{ got []time.Duration }

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.got = append(s.got, d)
	return nil
}

func newTestClient(t *testing.T, h http.HandlerFunc, rec Recorder) (*Client, *sleeps, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sl := &sleeps{}
	c, err := New(Config{BaseURL: srv.URL, APIKey: fakeKey, Recorder: rec, Sleep: sl.sleep, Backoff: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return c, sl, srv
}

func TestSemChaveNaoSobe(t *testing.T) {
	if _, err := New(Config{APIKey: "  "}); !errors.Is(err, ErrMissingKey) {
		t.Fatalf("esperava ErrMissingKey, veio %v", err)
	}
}

func TestEnviaHeaderDaChaveENaoPoeNaURL(t *testing.T) {
	var gotHeader, gotURL string
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(KeyHeader)
		gotURL = r.URL.String()
		fmt.Fprint(w, `{"gecko_says":"(V3) To the Moon!"}`)
	}, nil)
	if _, err := c.Get(context.Background(), "/ping", map[string]string{"b": "2", "a": "x y"}); err != nil {
		t.Fatal(err)
	}
	if gotHeader != fakeKey {
		t.Errorf("header da chave ausente")
	}
	if strings.Contains(gotURL, fakeKey) {
		t.Errorf("chave apareceu na URL: %s", gotURL)
	}
	if gotURL != "/ping?a=x+y&b=2" {
		t.Errorf("URL inesperada: %s", gotURL)
	}
}

func TestRegistroBrutoTemOsBytesEOHash(t *testing.T) {
	body := `{"a": 1,  "b":"x"}` + "\n" // espacos e quebra de linha de proposito: nada de reformatar
	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }, rec)
	got, err := c.Get(context.Background(), "/simple/price", map[string]string{"ids": "solana"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	if !bytes.Equal(got.Body, []byte(body)) {
		t.Errorf("corpo alterado: %q", got.Body)
	}
	if got.BodySHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("hash %s", got.BodySHA256)
	}
	if got.Status != 200 || got.Attempts != 1 || got.Endpoint != "/simple/price" || got.Params["ids"] != "solana" {
		t.Errorf("registro: %+v", got)
	}
	if got.FetchedAt.Location() != time.UTC || got.FetchedAt.IsZero() {
		t.Errorf("FetchedAt deve ser UTC e preenchido: %v", got.FetchedAt)
	}
	if len(rec.recs) != 1 || rec.recs[0].ID != got.ID || rec.recs[0].BodySHA256 != got.BodySHA256 {
		t.Errorf("recorder nao recebeu o registro: %+v", rec.recs)
	}
	for k, v := range got.Params {
		if strings.Contains(k, "key") || strings.Contains(v, fakeKey) {
			t.Errorf("param suspeito: %s=%s", k, v)
		}
	}
}

func TestRetentaEm429RespeitandoRetryAfter(t *testing.T) {
	n := 0
	c, sl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			if n == 1 {
				w.Header().Set("Retry-After", "5")
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{}`)
	}, nil)
	rec, err := c.Get(context.Background(), "/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Attempts != 3 || c.Calls() != 3 {
		t.Errorf("tentativas=%d chamadas=%d", rec.Attempts, c.Calls())
	}
	want := []time.Duration{5 * time.Second, 200 * time.Millisecond}
	if len(sl.got) != 2 || sl.got[0] != want[0] || sl.got[1] != want[1] {
		t.Errorf("esperas %v, esperado %v", sl.got, want)
	}
}

func TestDesisteAposAsTentativasEDevolveHTTPError(t *testing.T) {
	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "falha com %s no corpo", fakeKey)
	}, rec)
	got, err := c.Get(context.Background(), "/ping", nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 503 || he.Attempts != 4 {
		t.Fatalf("erro: %v", err)
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("chave vazou no erro: %v", err)
	}
	if got == nil || len(rec.recs) != 1 || rec.recs[0].Status != 503 {
		t.Errorf("a resposta de falha tambem deve ser registrada")
	}
	if c.Calls() != 4 {
		t.Errorf("chamadas=%d", c.Calls())
	}
}

func TestNaoRetentaEm4xx(t *testing.T) {
	c, sl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, nil)
	_, err := c.Get(context.Background(), "/ping", nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 401 || he.Attempts != 1 || len(sl.got) != 0 || c.Calls() != 1 {
		t.Fatalf("err=%v esperas=%v chamadas=%d", err, sl.got, c.Calls())
	}
}

type errTransport struct{}

func (errTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("conexao falhou usando %s", fakeKey)
}

func TestFalhaDeRedeRetentaERedigeAChave(t *testing.T) {
	sl := &sleeps{}
	c, err := New(Config{BaseURL: "http://127.0.0.1:9", APIKey: fakeKey, Sleep: sl.sleep, MaxRetries: 2,
		HTTPClient: &http.Client{Transport: errTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(context.Background(), "/ping", nil)
	if err == nil {
		t.Fatal("esperava erro")
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("chave vazou no erro de rede: %v", err)
	}
	if c.Calls() != 3 {
		t.Errorf("chamadas=%d, esperado 3", c.Calls())
	}
}

func TestFalhaDoRecorderFalhaAChamada(t *testing.T) {
	rec := &memRecorder{fail: errors.New("disco cheio")}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) }, rec)
	if _, err := c.Get(context.Background(), "/ping", nil); err == nil || !strings.Contains(err.Error(), "disco cheio") {
		t.Fatalf("esperava erro do recorder, veio %v", err)
	}
}

func TestContextoCanceladoPara(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { cancel(); w.WriteHeader(500) }, nil)
	if _, err := c.Get(ctx, "/ping", nil); err == nil {
		t.Fatal("esperava erro")
	}
}

func TestEndpointPrecisaComecarComBarra(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	if _, err := c.Get(context.Background(), "ping", nil); err == nil {
		t.Fatal("esperava erro")
	}
}

// A chave nunca pode aparecer em log, em erro nem no registro. Aqui o log do
// pacote log e capturado durante um fluxo com sucesso e com falha.
func TestChaveNuncaApareceEmLogErroOuRegistro(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	rec := &memRecorder{}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/falha" {
			w.WriteHeader(500)
			fmt.Fprint(w, "erro "+fakeKey)
			return
		}
		fmt.Fprint(w, `{}`)
	}, rec)
	var all strings.Builder
	if _, err := c.Get(context.Background(), "/ok", map[string]string{"x": "1"}); err != nil {
		all.WriteString(err.Error())
	}
	if _, err := c.Get(context.Background(), "/falha", nil); err != nil {
		all.WriteString(err.Error())
	}
	all.WriteString(logs.String())
	for _, r := range rec.recs {
		all.WriteString(fmt.Sprintf("%+v", r.Params))
		all.WriteString(r.Endpoint + r.ID)
	}
	if strings.Contains(all.String(), fakeKey) {
		t.Fatalf("chave vazou")
	}
}

func TestBaseURLInsegurasSaoRecusadas(t *testing.T) {
	ruins := []string{
		"http://pro-api.coingecko.com/api/v3",          // sem TLS
		"https://evil.example.com/api/v3",              // host desconhecido
		"https://pro-api.coingecko.com.evil.io/api/v3", // sufixo enganoso
		"https://user:pw@pro-api.coingecko.com/api/v3", // credenciais na URL // secrets-scan:allow
		"https://pro-api.coingecko.com/api/v3?k=1",     // query
		"ftp://pro-api.coingecko.com/",                 // esquema
		"pro-api.coingecko.com/api/v3",                 // sem esquema
	}
	for _, u := range ruins {
		if _, err := New(Config{BaseURL: u, APIKey: fakeKey}); !errors.Is(err, ErrBadBaseURL) {
			t.Errorf("%q deveria ser recusada, veio %v", u, err)
		}
	}
	for _, u := range []string{"", "https://pro-api.coingecko.com/api/v3", "http://127.0.0.1:9/x", "http://localhost:1"} {
		if _, err := New(Config{BaseURL: u, APIKey: fakeKey}); err != nil {
			t.Errorf("%q deveria passar: %v", u, err)
		}
	}
}

// Go repassa headers customizados em redirect para outro host; por isso o
// cliente recusa qualquer redirect e a chave nunca chega ao destino.
func TestNaoSegueRedirectENaoVazaAChave(t *testing.T) {
	var leaked bool
	alvo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(KeyHeader) != "" {
			leaked = true
		}
	}))
	defer alvo.Close()
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, alvo.URL+"/roubo", http.StatusFound)
	}, nil)
	_, err := c.Get(context.Background(), "/ping", nil)
	if err == nil {
		t.Fatal("esperava erro")
	}
	if leaked {
		t.Fatal("a chave chegou ao host do redirect")
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Fatal("chave no erro")
	}
}
