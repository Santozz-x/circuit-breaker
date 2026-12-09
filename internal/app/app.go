// Package app builds the gateway from the environment configuration: it
// validates everything at startup (fail fast), opens the database, registers
// the policy in use and returns the ready handler. main stays thin and what
// decides is testable.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/analyst/gemini"
	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

// ErrConfig: invalid environment configuration.
var ErrConfig = errors.New("app: invalid configuration")

// Secret is a value that is never printed: fmt, %v, %+v, %#v, log and JSON
// show "[redacted]". Use string(s) only at the exact point of use.
type Secret string

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return "[redacted]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Config is the configuration read from the environment.
type Config struct {
	Listen      string
	DBPath      string
	PolicyPath  string
	AssetsPath  string
	AgentsPath  string
	BaseURL     string
	APIKey      Secret
	AllowRemote bool
	// RatePerMinute is the per-agent request limit (CB_RATE_PER_MINUTE; 0 = default).
	RatePerMinute int

	// LLM analyst (T6.2): only used, and then required, when the policy has
	// analyst.required. The endpoint is not configurable: the key goes to one host.
	GeminiKey   Secret
	GeminiModel string // GEMINI_MODEL; empty = gemini.DefaultModel

	// Anchoring (CB_ANCHOR=1): the gateway anchors decisions on devnet in the background.
	Anchor       bool
	RPCURL       Secret // may carry the provider key: never printed
	KeypairPath  string
	AnchorPubkey string
	AnchorEvery  time.Duration
}

// newChain exists so the tests can swap the network.
var newChain = func(rawURL string) (anchor.Chain, error) { return anchor.NewRPCChain(rawURL) }

// newModel exists so the tests can swap the LLM provider.
var newModel = func(key Secret, model string) (analyst.Model, error) {
	return gemini.New(string(key), model)
}

// Default values.
const (
	DefaultListen = "127.0.0.1:8080"
	DefaultDB     = "data/circuit-breaker.db"
)

// LoadConfig reads the environment through getenv (os.Getenv in production).
func LoadConfig(getenv func(string) string) (Config, error) {
	or := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	c := Config{
		Listen:      or("CB_LISTEN", DefaultListen),
		DBPath:      or("CB_DB", DefaultDB),
		PolicyPath:  or("CB_POLICY", "config/policy.yaml"),
		AssetsPath:  or("CB_ASSETS", "config/assets.json"),
		AgentsPath:  or("CB_AGENTS", "config/agents.yaml"),
		BaseURL:     or("COINGECKO_BASE_URL", ""),
		APIKey:      Secret(strings.TrimSpace(getenv("COINGECKO_API_KEY"))),
		GeminiKey:   Secret(strings.TrimSpace(getenv("GEMINI_API_KEY"))),
		GeminiModel: or("GEMINI_MODEL", ""),
	}
	switch strings.TrimSpace(getenv("CB_ALLOW_REMOTE")) {
	case "", "0":
	case "1":
		c.AllowRemote = true
	default:
		return c, fmt.Errorf("%w: CB_ALLOW_REMOTE must be 0 or 1", ErrConfig)
	}
	if c.APIKey == "" {
		return c, fmt.Errorf("%w: COINGECKO_API_KEY missing (see .env.example)", ErrConfig)
	}
	if v := strings.TrimSpace(getenv("CB_RATE_PER_MINUTE")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 6000 {
			return c, fmt.Errorf("%w: CB_RATE_PER_MINUTE must be an integer from 1 to 6000", ErrConfig)
		}
		c.RatePerMinute = n
	}
	switch strings.TrimSpace(getenv("CB_ANCHOR")) {
	case "", "0":
	case "1":
		c.Anchor = true
		c.RPCURL = Secret(strings.TrimSpace(getenv("SOLANA_RPC_URL")))
		c.KeypairPath = strings.TrimSpace(getenv("GATEWAY_KEYPAIR_PATH"))
		c.AnchorPubkey = strings.TrimSpace(getenv("CB_ANCHOR_PUBKEY"))
		c.AnchorEvery = 10 * time.Second
		if c.RPCURL == "" || c.KeypairPath == "" || c.AnchorPubkey == "" {
			return c, fmt.Errorf("%w: CB_ANCHOR=1 requires SOLANA_RPC_URL, GATEWAY_KEYPAIR_PATH and CB_ANCHOR_PUBKEY", ErrConfig)
		}
		if _, err := anchor.CheckRPCURL(string(c.RPCURL)); err != nil {
			return c, fmt.Errorf("%w: SOLANA_RPC_URL refused (https only; details omitted)", ErrConfig)
		}
		if _, err := solana.PublicKeyFromBase58(c.AnchorPubkey); err != nil {
			return c, fmt.Errorf("%w: invalid CB_ANCHOR_PUBKEY", ErrConfig)
		}
	default:
		return c, fmt.Errorf("%w: CB_ANCHOR must be 0 or 1", ErrConfig)
	}
	if err := checkListen(c.Listen, c.AllowRemote); err != nil {
		return c, err
	}
	return c, nil
}

// checkListen refuses an address that is not loopback without explicit
// authorization: the gateway has no TLS of its own and holds decisions about a wallet.
func checkListen(addr string, allowRemote bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("%w: CB_LISTEN %q is not host:port", ErrConfig, addr)
	}
	if allowRemote {
		return nil
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%w: CB_LISTEN %q exposes the gateway outside the machine and it has no TLS of its own; use loopback, or CB_ALLOW_REMOTE=1 behind a TLS proxy", ErrConfig, addr)
}

// App is the built gateway.
type App struct {
	Handler *gateway.Handler
	Store   *store.Store
	Policy  *policy.Policy
	Config  Config
	// PolicyChanged says whether this startup stored a policy_change.
	PolicyChanged bool
	// Breaker is the circuit breaker monitor (nil when the policy has none).
	Breaker *breaker.Monitor
	assets  []market.Asset
	// Anchor is the anchoring service (nil when CB_ANCHOR is off).
	Anchor *anchor.Service
	Log    *log.Logger
}

// Build validates everything and builds the gateway. Any error here must prevent the start.
func Build(ctx context.Context, cfg Config, logger *log.Logger, now func() time.Time) (*App, error) {
	if now == nil {
		now = time.Now
	}
	pol, err := policy.LoadFile(cfg.PolicyPath)
	if err != nil {
		return nil, err
	}
	reg, err := market.LoadRegistry(cfg.AssetsPath)
	if err != nil {
		return nil, err
	}
	// Every asset of the policy must exist in the asset allowlist.
	for _, sym := range pol.Assets {
		if _, err := reg.BySymbol(sym); err != nil {
			return nil, fmt.Errorf("%w: policy asset %q does not exist in %s", ErrConfig, sym, cfg.AssetsPath)
		}
	}
	agents, err := gateway.LoadAgents(cfg.AgentsPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o700); err != nil {
		return nil, fmt.Errorf("%w: database folder: %v", ErrConfig, err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			st.Close()
		}
	}()
	// Defense in depth: besides the 0700 folder, the database file is owner-only.
	if err := os.Chmod(cfg.DBPath, 0o600); err != nil {
		return nil, fmt.Errorf("%w: database permission: %v", ErrConfig, err)
	}
	cg, err := coingecko.New(coingecko.Config{BaseURL: cfg.BaseURL, APIKey: string(cfg.APIKey), Recorder: st})
	if err != nil {
		return nil, err
	}
	changed, err := policy.Register(ctx, st, pol, "pol_"+pol.Hash()[:16], now())
	if err != nil {
		return nil, fmt.Errorf("registering policy: %w", err)
	}
	gwCfg := gateway.Config{
		Agents: agents, Registry: reg, Policy: pol, Ledger: st,
		Quotes: gateway.CoingeckoQuotes{Client: cg}, Audit: gateway.CoingeckoQuotes{Client: cg, AuditPools: pol.AuditPools()}, Now: now, Log: logger, RatePerMinute: cfg.RatePerMinute,
	}
	// A policy that requires the analyst does not start without a usable model:
	// the alternative is a gateway that blocks everything and nobody knows why.
	if pol.AnalystRequired() {
		if cfg.GeminiKey == "" {
			return nil, fmt.Errorf("%w: the policy requires the analyst and GEMINI_API_KEY is missing", ErrConfig)
		}
		m, err := newModel(cfg.GeminiKey, cfg.GeminiModel)
		if err != nil {
			return nil, fmt.Errorf("%w: analyst model: %v", ErrConfig, err)
		}
		gwCfg.Analyst = &analyst.Analyst{Model: m}
		if logger != nil {
			logger.Printf("analyst enabled: %s", m.Name())
		}
	}
	var monitor *breaker.Monitor
	if rules, on := pol.BreakerRules(); on {
		monitor = &breaker.Monitor{Rules: rules, PolicyHash: pol.Hash(), Getter: cg, Storage: st, Now: now, Log: logger}
		gwCfg.Breaker = monitor
	}
	h, err := gateway.New(gwCfg)
	if err != nil {
		return nil, err
	}
	a := &App{Handler: h, Store: st, Policy: pol, Config: cfg, PolicyChanged: changed, Log: logger, Breaker: monitor}
	for _, sym := range pol.Assets {
		asset, _ := reg.BySymbol(sym) // checked above
		a.assets = append(a.assets, asset)
	}
	if cfg.Anchor {
		if a.Anchor, err = buildAnchor(cfg, st, now); err != nil {
			return nil, err
		}
	}
	ok = true
	return a, nil
}

// buildAnchor validates the keypair (600 permission and expected public key)
// and builds the service. It fails at startup, never later: anchoring with the
// wrong wallet would store evidence that verify later refuses.
func buildAnchor(cfg Config, st *store.Store, now func() time.Time) (*anchor.Service, error) {
	key, err := anchor.LoadKeypair(cfg.KeypairPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if key.PublicKey().String() != cfg.AnchorPubkey {
		return nil, fmt.Errorf("%w: the gateway keypair does not match CB_ANCHOR_PUBKEY", ErrConfig)
	}
	chain, err := newChain(string(cfg.RPCURL))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	return &anchor.Service{Chain: chain, Signer: key, Ledger: st, Cluster: "devnet", Now: now}, nil
}

// anchorLoop anchors what is pending every AnchorEvery until ctx ends. An
// error never takes the gateway down: the decision is already stored and the
// anchor is reprocessed on the next round.
func (a *App) anchorLoop(ctx context.Context) {
	every := a.Config.AnchorEvery
	if every <= 0 {
		every = 10 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n, err := a.Anchor.AnchorPending(ctx)
		if a.Log != nil {
			if n > 0 {
				a.Log.Printf("anchoring: %d record(s) anchored", n)
			}
			if err != nil && ctx.Err() == nil {
				a.Log.Printf("anchoring: stopped at the first error: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// breakerEvery is how often the gateway reads the market on its own, so the
// breaker opens even when nobody is asking.
var breakerEvery = time.Minute

func (a *App) breakerLoop(ctx context.Context) {
	t := time.NewTicker(breakerEvery)
	defer t.Stop()
	for {
		for _, asset := range a.assets {
			if st := a.Breaker.Check(ctx, asset); st.Err != nil && a.Log != nil && ctx.Err() == nil {
				a.Log.Printf("breaker %s: no usable reading: %v", asset.Symbol, st.Err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Serve starts the server and shuts it down gracefully when ctx ends.
func (a *App) Serve(ctx context.Context) error {
	if a.Anchor != nil {
		done := make(chan struct{})
		actx, stop := context.WithCancel(ctx)
		go func() { defer close(done); a.anchorLoop(actx) }()
		defer func() { stop(); <-done }()
	}
	if a.Breaker != nil {
		done := make(chan struct{})
		bctx, stop := context.WithCancel(ctx)
		go func() { defer close(done); a.breakerLoop(bctx) }()
		defer func() { stop(); <-done }()
	}
	srv := a.Handler.Server(a.Config.Listen)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shCtx); err != nil {
			return err
		}
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
