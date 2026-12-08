// Package app monta o gateway a partir da configuracao do ambiente: valida
// tudo na subida (falha rapida), abre o banco, registra a politica em uso e
// devolve o handler pronto. O main fica fino e o que decide esta testavel.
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
	"strings"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

// ErrConfig: configuracao de ambiente invalida.
var ErrConfig = errors.New("app: configuracao invalida")

// Secret e um valor que nunca se imprime: fmt, %v, %+v, %#v, log e JSON
// mostram "[redacted]". Use string(s) so no ponto exato de uso.
type Secret string

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return "[redacted]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Config e a configuracao lida do ambiente.
type Config struct {
	Listen      string
	DBPath      string
	PolicyPath  string
	AssetsPath  string
	AgentsPath  string
	BaseURL     string
	APIKey      Secret
	AllowRemote bool
}

// Valores padrao.
const (
	DefaultListen = "127.0.0.1:8080"
	DefaultDB     = "data/circuit-breaker.db"
)

// LoadConfig le o ambiente via getenv (os.Getenv em producao).
func LoadConfig(getenv func(string) string) (Config, error) {
	or := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	c := Config{
		Listen:     or("CB_LISTEN", DefaultListen),
		DBPath:     or("CB_DB", DefaultDB),
		PolicyPath: or("CB_POLICY", "config/policy.yaml"),
		AssetsPath: or("CB_ASSETS", "config/assets.json"),
		AgentsPath: or("CB_AGENTS", "config/agents.yaml"),
		BaseURL:    or("COINGECKO_BASE_URL", ""),
		APIKey:     Secret(strings.TrimSpace(getenv("COINGECKO_API_KEY"))),
	}
	switch strings.TrimSpace(getenv("CB_ALLOW_REMOTE")) {
	case "", "0":
	case "1":
		c.AllowRemote = true
	default:
		return c, fmt.Errorf("%w: CB_ALLOW_REMOTE deve ser 0 ou 1", ErrConfig)
	}
	if c.APIKey == "" {
		return c, fmt.Errorf("%w: COINGECKO_API_KEY ausente (veja .env.example)", ErrConfig)
	}
	if err := checkListen(c.Listen, c.AllowRemote); err != nil {
		return c, err
	}
	return c, nil
}

// checkListen recusa endereco que nao e loopback sem autorizacao explicita: o
// gateway nao tem TLS proprio e guarda decisoes sobre uma carteira.
func checkListen(addr string, allowRemote bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("%w: CB_LISTEN %q nao e host:porta", ErrConfig, addr)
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
	return fmt.Errorf("%w: CB_LISTEN %q expoe o gateway fora da maquina e ele nao tem TLS proprio; use loopback, ou CB_ALLOW_REMOTE=1 atras de um proxy com TLS", ErrConfig, addr)
}

// App e o gateway montado.
type App struct {
	Handler *gateway.Handler
	Store   *store.Store
	Policy  *policy.Policy
	Config  Config
	// PolicyChanged diz se esta subida gravou um policy_change.
	PolicyChanged bool
}

// Build valida tudo e monta o gateway. Qualquer erro aqui deve impedir a subida.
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
	// Todo ativo da politica precisa existir na allowlist de ativos.
	for _, sym := range pol.Assets {
		if _, err := reg.BySymbol(sym); err != nil {
			return nil, fmt.Errorf("%w: ativo %q da politica nao existe em %s", ErrConfig, sym, cfg.AssetsPath)
		}
	}
	agents, err := gateway.LoadAgents(cfg.AgentsPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o700); err != nil {
		return nil, fmt.Errorf("%w: pasta do banco: %v", ErrConfig, err)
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
	// Defesa em profundidade: alem da pasta 0700, o arquivo do banco so para o dono.
	if err := os.Chmod(cfg.DBPath, 0o600); err != nil {
		return nil, fmt.Errorf("%w: permissao do banco: %v", ErrConfig, err)
	}
	cg, err := coingecko.New(coingecko.Config{BaseURL: cfg.BaseURL, APIKey: string(cfg.APIKey), Recorder: st})
	if err != nil {
		return nil, err
	}
	changed, err := policy.Register(ctx, st, pol, "pol_"+pol.Hash()[:16], now())
	if err != nil {
		return nil, fmt.Errorf("registrar politica: %w", err)
	}
	h, err := gateway.New(gateway.Config{
		Agents: agents, Registry: reg, Policy: pol, Ledger: st,
		Quotes: gateway.CoingeckoQuotes{Client: cg}, Now: now, Log: logger,
	})
	if err != nil {
		return nil, err
	}
	ok = true
	return &App{Handler: h, Store: st, Policy: pol, Config: cfg, PolicyChanged: changed}, nil
}

// Serve sobe o servidor e o derruba com graciosidade quando ctx termina.
func (a *App) Serve(ctx context.Context) error {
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
