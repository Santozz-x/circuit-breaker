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

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/breaker"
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

// Ledger is what the gateway needs from the evidence storage.
type Ledger interface {
	AppendEvidence(ctx context.Context, r *evidence.Record) error
	GetEvidence(ctx context.Context, id string) (*evidence.Record, error)
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
}

// QuoteSource delivers the USD price of the mainnet mint of the asset.
type QuoteSource interface {
	Price(ctx context.Context, a market.Asset) (*market.Quote, error)
}

// AuditSource checks the primary price against a second source (T6.1). It is
// only queried when the policy requires an audit.
type AuditSource interface {
	Audit(ctx context.Context, a market.Asset, primary *market.Quote) *market.Audit
}

// AnalystSource is the LLM review of an approved decision (T6.2). It is only
// called when the policy requires it, and only over a decision every other
// rule approved. *analyst.Analyst implements it.
type AnalystSource interface {
	Review(ctx context.Context, facts []analyst.Fact) *analyst.Outcome
}

// BreakerSource reads the circuit breaker of an asset (T4). Only used when the
// policy has the breaker. *breaker.Monitor implements it.
type BreakerSource interface {
	Check(ctx context.Context, a market.Asset) breaker.Status
}

// CoingeckoQuotes is the production source: /simple/token_price, which reports
// the price timestamp.
type CoingeckoQuotes struct {
	Client market.Getter
	// AuditPools is the pool of each asset used as second source (policy audit.pools).
	AuditPools map[string]string
}

// Price implements QuoteSource.
func (c CoingeckoQuotes) Price(ctx context.Context, a market.Asset) (*market.Quote, error) {
	return market.SimplePrice(ctx, c.Client, a)
}

// Audit implements AuditSource with the onchain price of the same mint.
func (c CoingeckoQuotes) Audit(ctx context.Context, a market.Asset, primary *market.Quote) *market.Audit {
	return market.AuditPrice(ctx, c.Client, a, primary, c.AuditPools[a.Symbol])
}

// Config builds the handler. Everything is required except Now, Log,
// RatePerMinute, Audit and Analyst (each becomes required when the policy
// requires it).
type Config struct {
	Agents   *Agents
	Registry *market.Registry
	Policy   *policy.Policy
	Ledger   Ledger
	Quotes   QuoteSource
	Audit    AuditSource
	Analyst  AnalystSource
	Breaker  BreakerSource
	Now      func() time.Time
	Log      *log.Logger
	// RatePerMinute is the per-agent request limit (0 = DefaultRatePerMinute).
	RatePerMinute int
}

// Handler is the gateway http.Handler.
type Handler struct {
	cfg      Config
	keyLocks [lockStripes]sync.Mutex
	decideMu sync.Mutex // serializes "daily spend -> decision -> storing"
	limit    *limiter
}

// New validates the configuration.
func New(cfg Config) (*Handler, error) {
	if cfg.Agents == nil || cfg.Registry == nil || cfg.Policy == nil || cfg.Ledger == nil || cfg.Quotes == nil {
		return nil, errors.New("gateway: Agents, Registry, Policy, Ledger and Quotes are required")
	}
	if cfg.Policy.AuditEnabled() && cfg.Audit == nil {
		return nil, errors.New("gateway: the policy requires a second-source audit, but Audit was not configured")
	}
	if cfg.Policy.AnalystRequired() && cfg.Analyst == nil {
		return nil, errors.New("gateway: the policy requires an analyst review, but Analyst was not configured")
	}
	if _, on := cfg.Policy.BreakerRules(); on && cfg.Breaker == nil {
		return nil, errors.New("gateway: the policy has a breaker, but Breaker was not configured")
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

// Server returns an http.Server with the timeouts that keep a slow connection
// from holding the gateway.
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

// ServeHTTP routes. Any other route or method is refused.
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
	// 1. Authentication before reading the body.
	agentID, ok := h.cfg.Agents.Authenticate(bearerToken(r))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="circuit-breaker"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// 1b. Per-agent limit, after authentication and before any cost.
	if ok, wait := h.limit.allow(agentID, h.cfg.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	// 2. Request format.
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

// decisionID is deterministic: the same (agent, request_id) always lands on
// the same record, and database uniqueness is the last barrier against a
// duplicate.
func decisionID(agentID, requestID string) string { return "dec_" + agentID + "_" + requestID }

func (h *Handler) process(ctx context.Context, agentID string, req *Request) (any, int) {
	id := decisionID(agentID, req.RequestID)
	unlock := h.lockKey(id)
	defer unlock()

	// Repeated? Return the original decision, without re-evaluating or calling Coingecko.
	existing, err := h.cfg.Ledger.GetEvidence(ctx, id)
	switch {
	case err == nil:
		if !sameIntent(existing, req) {
			return map[string]string{"error": "request_id_reused_with_different_intent"}, http.StatusConflict
		}
		return responseFrom(existing, true), http.StatusOK
	case !errors.Is(err, store.ErrNotFound):
		h.cfg.Log.Printf("agent=%s request=%s error=reading_existing_decision: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}

	// Asset and price (outside the global lock: the network is slow).
	in := policy.Inputs{Intent: policy.Intent{
		RequestID: req.RequestID, Agent: agentID, Symbol: req.Asset, Amount: req.Amount, Destination: req.Destination,
	}}
	if asset, err := h.cfg.Registry.BySymbol(req.Asset); err != nil {
		in.QuoteErr = err // outside the asset allowlist: NO_COVERAGE
	} else {
		in.Asset = asset
		in.Quote, in.QuoteErr = h.cfg.Quotes.Price(ctx, asset)
		if in.QuoteErr != nil {
			in.Quote = nil
		}
		// Second source: only when the policy requires it and there is a price to check.
		if in.Quote != nil && h.cfg.Policy.AuditEnabled() {
			in.Audit = h.cfg.Audit.Audit(ctx, asset, in.Quote)
		}
	}

	// Circuit breaker: its own signals, also outside the lock.
	if _, on := h.cfg.Policy.BreakerRules(); on && in.Asset.Symbol != "" {
		st := h.cfg.Breaker.Check(ctx, in.Asset)
		in.Breaker = &st
	}

	// Analyst: outside the lock too (a model call is slower than the network).
	if in.Quote != nil && h.cfg.Policy.AnalystRequired() {
		in.Analyst = h.reviewByAnalyst(ctx, in)
	}

	// Decision: daily spend, evaluation and storing as a single block, so two
	// simultaneous approvals cannot together exceed the daily limit.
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
		h.cfg.Log.Printf("agent=%s request=%s error=building_evidence: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}
	if err := h.cfg.Ledger.AppendEvidence(ctx, rec); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			if again, gerr := h.cfg.Ledger.GetEvidence(ctx, id); gerr == nil && sameIntent(again, req) {
				return responseFrom(again, true), http.StatusOK
			}
		}
		h.cfg.Log.Printf("agent=%s request=%s error=storing_evidence: %v", agentID, req.RequestID, err)
		return internalError(), http.StatusInternalServerError
	}
	codes := make([]string, len(d.Reasons))
	for i, r := range d.Reasons {
		codes[i] = r.Code
	}
	h.cfg.Log.Printf("agent=%s request=%s decision=%s verdict=%s reasons=%s", agentID, req.RequestID, id, d.Verdict, strings.Join(codes, ","))
	return responseFrom(rec, false), http.StatusOK
}

// dailySpent sums the value of the APPROVE decisions in the sliding 24 h
// window, from all agents (the limit belongs to the wallet, not to the agent).
// Approved-but-not-yet-executed counts as spent: it is the conservative choice.
// Any unreadable record is an error, and an error becomes BLOCK.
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
			return nil, fmt.Errorf("decision %s approved without a readable value", r.ID)
		}
		total.Add(total, v)
	}
	return total, nil
}

// reviewByAnalyst asks the analyst only when every other rule approves. The
// daily spend is not known yet (it is read inside the lock), so the pre-check
// uses zero: spend can only add refusals, so a refusal at zero is a refusal at
// any spend, and the model is not paid for a decision that will be blocked.
// What the model is shown comes from the body of that decision, which is the
// same function verify uses, so the two cannot drift apart.
func (h *Handler) reviewByAnalyst(ctx context.Context, in policy.Inputs) *analyst.Outcome {
	pre := in
	pre.Now = h.cfg.Now()
	pre.DailySpentUSD, pre.SpentErr = new(big.Rat), nil
	d := h.cfg.Policy.EvaluateBase(pre)
	if d.Verdict != policy.Approve {
		return nil
	}
	return h.cfg.Analyst.Review(ctx, analyst.FactsFromBody(d.Body()))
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

// responseFrom builds the response only from the stored record: the new and
// the repeated response come from the same place and cannot diverge. Only
// reason codes go to the agent; the detail stays in the evidence.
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
