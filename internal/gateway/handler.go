package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math/big"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

const (
	maxBodyBytes   = 4 << 10
	requestTimeout = 20 * time.Second
	dailyWindow    = 24 * time.Hour
	lockStripes    = 64
)

// Ledger e o que o gateway precisa do armazenamento de evidencia.
type Ledger interface {
	AppendEvidence(ctx context.Context, r *evidence.Record) error
	GetEvidence(ctx context.Context, id string) (*evidence.Record, error)
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
}

// QuoteSource entrega o preco em USD do mint de mainnet do ativo.
type QuoteSource interface {
	Price(ctx context.Context, a market.Asset) (*market.Quote, error)
}

// AuditSource confere o preco principal por uma segunda fonte (T6.1). So e
// consultada quando a politica exige auditoria.
type AuditSource interface {
	Audit(ctx context.Context, a market.Asset, primary *market.Quote) *market.Audit
}

// CoingeckoQuotes e a fonte de producao: /simple/token_price, que informa o
// instante do preco.
type CoingeckoQuotes struct{ Client market.Getter }

// Price implementa QuoteSource.
func (c CoingeckoQuotes) Price(ctx context.Context, a market.Asset) (*market.Quote, error) {
	return market.SimplePrice(ctx, c.Client, a)
}

// Audit implementa AuditSource com o preco onchain do mesmo mint.
func (c CoingeckoQuotes) Audit(ctx context.Context, a market.Asset, primary *market.Quote) *market.Audit {
	return market.AuditPrice(ctx, c.Client, a, primary)
}

// Config monta o handler. Tudo e obrigatorio, menos Now, Log, RatePerMinute e
// Audit (que passa a ser obrigatorio quando a politica exige auditoria).
type Config struct {
	Agents   *Agents
	Registry *market.Registry
	Policy   *policy.Policy
	Ledger   Ledger
	Quotes   QuoteSource
	Audit    AuditSource
	Now      func() time.Time
	Log      *log.Logger
	// RatePerMinute e o limite de pedidos por agente (0 = DefaultRatePerMinute).
	RatePerMinute int
}

// Handler e o http.Handler do gateway.
type Handler struct {
	cfg      Config
	keyLocks [lockStripes]sync.Mutex
	decideMu sync.Mutex // serializa "gasto do dia -> decisao -> gravacao"
	limit    *limiter
}

// New valida a configuracao.
func New(cfg Config) (*Handler, error) {
	if cfg.Agents == nil || cfg.Registry == nil || cfg.Policy == nil || cfg.Ledger == nil || cfg.Quotes == nil {
		return nil, errors.New("gateway: Agents, Registry, Policy, Ledger e Quotes sao obrigatorios")
	}
	if cfg.Policy.AuditEnabled() && cfg.Audit == nil {
		return nil, errors.New("gateway: a politica exige auditoria por segunda fonte, mas Audit nao foi configurado")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = log.New(discard{}, "", 0)
	}
	return &Handler{cfg: cfg, limit: newLimiter(cfg.RatePerMinute)}, nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Server devolve um http.Server com os timeouts que impedem conexao lenta de
// segurar o gateway.
func (h *Handler) Server(addr string) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
}

// ServeHTTP roteia. Qualquer outra rota ou metodo e recusado.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	switch r.URL.Path {
	case "/healthz":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "/v1/requests":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		h.handleRequest(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	}
}

func (h *Handler) handleRequest(w http.ResponseWriter, r *http.Request) {
	// 1. Autenticacao antes de ler o corpo.
	agentID, ok := h.cfg.Agents.Authenticate(bearerToken(r))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="circuit-breaker"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// 1b. Limite por agente, depois da autenticacao e antes de qualquer custo.
	if ok, wait := h.limit.allow(agentID, h.cfg.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	// 2. Formato do pedido.
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "content_type_must_be_application_json"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable_body"})
		return
	}
	req, serr := parseRequest(body)
	if serr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "field": serr.Field, "code": serr.Code})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	resp, status := h.process(ctx, agentID, req)
	writeJSON(w, status, resp)
}

// decisionID e deterministico: o mesmo (agente, request_id) cai sempre no
// mesmo registro, e a unicidade do banco e a ultima barreira contra duplicata.
func decisionID(agentID, requestID string) string { return "dec_" + agentID + "_" + requestID }

func (h *Handler) process(ctx context.Context, agentID string, req *Request) (any, int) {
	id := decisionID(agentID, req.RequestID)
	unlock := h.lockKey(id)
	defer unlock()

	// Repetido? Devolve a decisao original, sem reavaliar nem chamar a Coingecko.
	existing, err := h.cfg.Ledger.GetEvidence(ctx, id)
	switch {
	case err == nil:
		if !sameIntent(existing, req) {
			return map[string]string{"error": "request_id_reused_with_different_intent"}, http.StatusConflict
		}
		return responseFrom(existing, true), http.StatusOK
	case !errors.Is(err, store.ErrNotFound):
		h.cfg.Log.Printf("agente=%s request=%s erro=ler_decisao_existente: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}

	// Ativo e preco (fora do lock global: a rede e lenta).
	in := policy.Inputs{Intent: policy.Intent{
		RequestID: req.RequestID, Agent: agentID, Symbol: req.Asset, Amount: req.Amount, Destination: req.Destination,
	}}
	if asset, err := h.cfg.Registry.BySymbol(req.Asset); err != nil {
		in.QuoteErr = err // fora da allowlist de ativos: NO_COVERAGE
	} else {
		in.Asset = asset
		in.Quote, in.QuoteErr = h.cfg.Quotes.Price(ctx, asset)
		if in.QuoteErr != nil {
			in.Quote = nil
		}
		// Segunda fonte: so quando a politica exige e ha preco a conferir.
		if in.Quote != nil && h.cfg.Policy.AuditEnabled() {
			in.Audit = h.cfg.Audit.Audit(ctx, asset, in.Quote)
		}
	}

	// Decisao: gasto do dia, avaliacao e gravacao em bloco unico, para duas
	// aprovacoes simultaneas nao passarem juntas do limite diario.
	h.decideMu.Lock()
	defer h.decideMu.Unlock()
	in.Now = h.cfg.Now()
	in.DailySpentUSD, in.SpentErr = h.dailySpent(ctx, in.Now)
	if in.SpentErr != nil {
		in.DailySpentUSD = nil
	}
	d := h.cfg.Policy.Evaluate(in)
	rec, err := d.Record(id, "")
	if err != nil {
		h.cfg.Log.Printf("agente=%s request=%s erro=montar_evidencia: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}
	if err := h.cfg.Ledger.AppendEvidence(ctx, rec); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			if again, gerr := h.cfg.Ledger.GetEvidence(ctx, id); gerr == nil && sameIntent(again, req) {
				return responseFrom(again, true), http.StatusOK
			}
		}
		h.cfg.Log.Printf("agente=%s request=%s erro=gravar_evidencia: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}
	codes := make([]string, len(d.Reasons))
	for i, r := range d.Reasons {
		codes[i] = r.Code
	}
	h.cfg.Log.Printf("agente=%s request=%s decisao=%s verdict=%s motivos=%s", agentID, req.RequestID, id, d.Verdict, strings.Join(codes, ","))
	return responseFrom(rec, false), http.StatusOK
}

// dailySpent soma o valor das decisoes APPROVE da janela movel de 24 h, de
// todos os agentes (o limite e da carteira, nao do agente). Aprovado e ainda
// nao executado conta como gasto: e a escolha conservadora. Qualquer registro
// ilegivel e erro, e erro vira BLOCK.
func (h *Handler) dailySpent(ctx context.Context, now time.Time) (*big.Rat, error) {
	recs, err := h.cfg.Ledger.ListEvidenceByTypeSince(ctx, policy.TypeDecision, now.Add(-dailyWindow))
	if err != nil {
		return nil, err
	}
	total := new(big.Rat)
	for _, r := range recs {
		if r.Body["verdict"] != string(policy.Approve) {
			continue
		}
		val, _ := r.Body["valuation"].(map[string]any)
		s, _ := val["value_usd"].(string)
		v, ok := new(big.Rat).SetString(s)
		if !ok || v.Sign() < 0 {
			return nil, fmt.Errorf("decisao %s aprovada sem valor legivel", r.ID)
		}
		total.Add(total, v)
	}
	return total, nil
}

func sameIntent(rec *evidence.Record, req *Request) bool {
	in, _ := rec.Body["intent"].(map[string]any)
	amount, _ := in["amount_base_units"].(json.Number)
	n, err := amount.Int64()
	return err == nil && in["request_id"] == req.RequestID && in["asset"] == req.Asset &&
		in["destination"] == req.Destination && uint64(n) == req.Amount
}

type response struct {
	RequestID        string   `json:"request_id"`
	DecisionID       string   `json:"decision_id"`
	Verdict          string   `json:"verdict"`
	Reasons          []string `json:"reasons"`
	ValueUSD         string   `json:"value_usd,omitempty"`
	ExpiresAt        string   `json:"expires_at,omitempty"`
	EvidenceHash     string   `json:"evidence_hash"`
	Duplicate        bool     `json:"duplicate"`
	ExecutionNetwork string   `json:"execution_network"`
	ValuationNetwork string   `json:"valuation_network"`
}

// responseFrom monta a resposta so a partir do registro gravado: a resposta
// nova e a repetida saem do mesmo lugar e nao podem divergir. So codigos de
// motivo vao ao agente; o detalhe fica na evidencia.
func responseFrom(rec *evidence.Record, dup bool) response {
	in, _ := rec.Body["intent"].(map[string]any)
	out := response{
		DecisionID: rec.ID, EvidenceHash: rec.Hash, Duplicate: dup, Reasons: []string{},
		ExecutionNetwork: "devnet", ValuationNetwork: "mainnet",
	}
	out.RequestID, _ = in["request_id"].(string)
	out.Verdict, _ = rec.Body["verdict"].(string)
	out.ExpiresAt, _ = rec.Body["expires_at"].(string)
	if val, ok := rec.Body["valuation"].(map[string]any); ok {
		out.ValueUSD, _ = val["value_usd"].(string)
	}
	if rs, ok := rec.Body["reasons"].([]any); ok {
		for _, r := range rs {
			if m, ok := r.(map[string]any); ok {
				if c, ok := m["code"].(string); ok {
					out.Reasons = append(out.Reasons, c)
				}
			}
		}
	}
	return out
}

func (h *Handler) lockKey(key string) func() {
	f := fnv.New32a()
	f.Write([]byte(key))
	m := &h.keyLocks[f.Sum32()%lockStripes]
	m.Lock()
	return m.Unlock
}

func bearerToken(r *http.Request) string {
	const p = "bearer "
	v := r.Header.Get("Authorization")
	if len(v) <= len(p) || !strings.EqualFold(v[:len(p)], p) {
		return ""
	}
	return strings.TrimSpace(v[len(p):])
}

func internalError() map[string]string { return map[string]string{"error": "internal_error"} }

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
