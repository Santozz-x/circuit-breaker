// Package coingecko e o cliente REST da Coingecko e o registro bruto de cada
// chamada. Tudo que o resto do sistema sabe sobre preco vem daqui, e cada
// resposta e guardada byte a byte com o seu SHA-256.
package coingecko

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// KeyHeader e o header de autenticacao do plano Pro/Analyst.
	KeyHeader = "x-cg-pro-api-key"

	defaultBaseURL    = "https://pro-api.coingecko.com/api/v3"
	defaultMaxRetries = 3
	defaultBackoff    = 500 * time.Millisecond
	maxBackoff        = 8 * time.Second
	maxBodyBytes      = 8 << 20
)

// ErrMissingKey: o cliente nao sobe sem chave.
var ErrMissingKey = errors.New("coingecko: chave de API ausente")

// ErrBadBaseURL: a URL base nao e um destino seguro para a chave.
var ErrBadBaseURL = errors.New("coingecko: BaseURL recusada")

// ErrRedirect: o servidor tentou redirecionar; o cliente nunca segue
// redirecionamento, porque o header da chave iria junto para o destino.
var ErrRedirect = errors.New("coingecko: redirecionamento recusado")

// allowedHosts sao os unicos hosts remotos que recebem a chave.
var allowedHosts = map[string]bool{"pro-api.coingecko.com": true}

// checkBaseURL so aceita https para um host da lista; http so em loopback
// (testes locais). Recusa usuario/senha, query e fragmento na URL, para a
// chave nunca viajar nem ser logada dentro dela.
func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: URL invalida", ErrBadBaseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: sem credenciais, query ou fragmento na URL", ErrBadBaseURL)
	}
	host := u.Hostname()
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	switch {
	case loopback && (u.Scheme == "http" || u.Scheme == "https"):
		return nil
	case u.Scheme == "https" && allowedHosts[host]:
		return nil
	}
	return fmt.Errorf("%w: so https para hosts conhecidos da Coingecko (ou loopback em teste)", ErrBadBaseURL)
}

// HTTPError e devolvido quando a resposta final nao e 2xx. Nunca carrega a
// chave: so o status, o endpoint e um trecho do corpo.
type HTTPError struct {
	Endpoint string
	Status   int
	Attempts int
	Snippet  string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("coingecko: %s respondeu HTTP %d apos %d tentativa(s): %s", e.Endpoint, e.Status, e.Attempts, e.Snippet)
}

// CallRecord e o registro bruto de uma chamada (T1.2). Body sao os bytes
// exatos recebidos; BodySHA256 e o hash deles. Params nao inclui a chave.
type CallRecord struct {
	ID         string
	Endpoint   string
	Params     map[string]string
	FetchedAt  time.Time
	Status     int
	Attempts   int
	Body       []byte
	BodySHA256 string
	DurationMs int64
}

// Recorder recebe cada chamada concluida (inclusive as que falharam com
// resposta HTTP). Se devolver erro, a chamada inteira falha: dado sem registro
// nao pode ser usado como evidencia.
type Recorder interface {
	RecordCall(ctx context.Context, rec CallRecord) error
}

// Config configura o Client. Clock e Sleep existem para os testes.
type Config struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	MaxRetries int
	Backoff    time.Duration
	Recorder   Recorder
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error
}

// Client e seguro para uso concorrente.
type Client struct {
	cfg   Config
	calls atomic.Int64 // chamadas HTTP enviadas (inclui tentativas repetidas)
	seq   atomic.Int64
}

// New valida a configuracao e devolve o cliente.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, ErrMissingKey
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if err := checkBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	} else {
		hc := *cfg.HTTPClient // copia: nao mexe no cliente de quem chamou
		cfg.HTTPClient = &hc
	}
	cfg.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirect }
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	} else if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaultMaxRetries
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = defaultBackoff
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	return &Client{cfg: cfg}, nil
}

// Calls devolve quantas requisicoes HTTP o cliente ja enviou (cada tentativa
// conta, porque a cota da chave conta assim).
func (c *Client) Calls() int64 { return c.calls.Load() }

// Get chama um endpoint (ex.: "/ping") com os parametros dados e devolve o
// registro bruto. Em 429 e 5xx repete com backoff exponencial, respeitando
// Retry-After. Em qualquer outro status nao 2xx devolve *HTTPError, mas o
// registro tambem e gravado e devolvido.
func (c *Client) Get(ctx context.Context, endpoint string, params map[string]string) (*CallRecord, error) {
	if !strings.HasPrefix(endpoint, "/") {
		return nil, fmt.Errorf("coingecko: endpoint deve comecar com /: %q", endpoint)
	}
	full := c.cfg.BaseURL + endpoint
	if q := encodeParams(params); q != "" {
		full += "?" + q
	}

	start := c.cfg.Now()
	rec := &CallRecord{
		ID:       fmt.Sprintf("cg_%d_%04d", start.UTC().UnixMilli(), c.seq.Add(1)),
		Endpoint: endpoint,
		Params:   copyParams(params),
	}

	var lastErr error
	for attempt := 1; attempt <= 1+c.cfg.MaxRetries; attempt++ {
		rec.Attempts = attempt
		body, status, retryAfter, err := c.do(ctx, full)
		if err != nil {
			lastErr = c.redact(err)
			if ctx.Err() != nil {
				return nil, lastErr
			}
			if attempt > c.cfg.MaxRetries {
				return nil, lastErr
			}
			if serr := c.cfg.Sleep(ctx, c.delay(attempt, 0)); serr != nil {
				return nil, serr
			}
			continue
		}
		rec.Status = status
		rec.Body = body
		if (status == http.StatusTooManyRequests || status >= 500) && attempt <= c.cfg.MaxRetries {
			if serr := c.cfg.Sleep(ctx, c.delay(attempt, retryAfter)); serr != nil {
				return nil, serr
			}
			continue
		}
		lastErr = nil
		break
	}
	if rec.Body == nil && lastErr != nil {
		return nil, lastErr
	}

	sum := sha256.Sum256(rec.Body)
	rec.BodySHA256 = hex.EncodeToString(sum[:])
	rec.FetchedAt = c.cfg.Now().UTC()
	rec.DurationMs = rec.FetchedAt.Sub(start.UTC()).Milliseconds()

	if c.cfg.Recorder != nil {
		if err := c.cfg.Recorder.RecordCall(ctx, *rec); err != nil {
			return rec, fmt.Errorf("coingecko: registrar chamada %s: %w", rec.ID, err)
		}
	}
	if rec.Status < 200 || rec.Status > 299 {
		return rec, &HTTPError{Endpoint: endpoint, Status: rec.Status, Attempts: rec.Attempts, Snippet: c.snippet(rec.Body)}
	}
	return rec, nil
}

func (c *Client) do(ctx context.Context, full string) (body []byte, status int, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set(KeyHeader, c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	c.calls.Add(1)
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, 0, 0, err
	}
	if len(body) > maxBodyBytes {
		return nil, 0, 0, fmt.Errorf("coingecko: resposta acima de %d bytes", maxBodyBytes)
	}
	if body == nil {
		body = []byte{}
	}
	return body, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After"), c.cfg.Now()), nil
}

func (c *Client) delay(attempt int, retryAfter time.Duration) time.Duration {
	d := c.cfg.Backoff << (attempt - 1)
	if d > maxBackoff || d <= 0 {
		d = maxBackoff
	}
	if retryAfter > d {
		d = retryAfter
	}
	return d
}

// redact tira a chave de qualquer erro (net/http inclui a URL, nao o header,
// mas nao custa garantir).
func (c *Client) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, c.cfg.APIKey) {
		return errors.New(strings.ReplaceAll(msg, c.cfg.APIKey, "[chave-removida]"))
	}
	return err
}

func (c *Client) snippet(b []byte) string {
	s := strings.ReplaceAll(string(b), c.cfg.APIKey, "[chave-removida]")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func encodeParams(p map[string]string) string {
	if len(p) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(url.QueryEscape(k))
		sb.WriteByte('=')
		sb.WriteString(url.QueryEscape(p[k]))
	}
	return sb.String()
}

func copyParams(p map[string]string) map[string]string {
	out := make(map[string]string, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ErrBodyHashMismatch: o corpo guardado nao bate com o SHA-256 registrado.
var ErrBodyHashMismatch = errors.New("coingecko: hash do corpo bruto nao confere")

// VerifyBody confere que Body ainda tem o hash registrado em BodySHA256.
func (c *CallRecord) VerifyBody() error {
	sum := sha256.Sum256(c.Body)
	if hex.EncodeToString(sum[:]) != c.BodySHA256 {
		return ErrBodyHashMismatch
	}
	return nil
}
