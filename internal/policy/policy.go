// Package policy carrega o arquivo de politica e decide, por regras
// deterministicas, se uma intencao de transferencia pode seguir. Nada aqui
// consulta rede, relogio ou LLM: tudo que a decisao usa entra por Inputs.
package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
)

// ErrInvalid: o arquivo de politica nao e valido. A subida deve falhar.
var ErrInvalid = errors.New("policy: politica invalida")

const maxFileBytes = 64 << 10

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	symbolRe = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)
	// Decimal simples com no maximo 6 casas: sem sinal e sem notacao cientifica.
	usdRe = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)
)

// Policy e a politica validada. Campos exportados vem do YAML; o resto e
// derivado na validacao e nao muda depois.
type Policy struct {
	SchemaVersion int           `yaml:"schema_version"`
	Name          string        `yaml:"name"`
	Version       int           `yaml:"version"`
	Limits        Limits        `yaml:"limits"`
	Assets        []string      `yaml:"assets"`
	Destinations  []string      `yaml:"destinations"`
	Data          DataRules     `yaml:"data"`
	Authorization Authorization `yaml:"authorization"`
	// Audit e opcional: ausente = sem conferencia por segunda fonte. Presente,
	// o preco so vale se a segunda fonte concordar (T6.1).
	Audit *AuditRules `yaml:"audit"`

	perOp, daily *big.Rat
	auditTol     *big.Rat
	assetSet     map[string]bool
	destSet      map[string]bool
	fresh        market.Freshness
	validity     time.Duration
	hash         string
}

// Limits sao os tetos em USD, como string decimal (ex.: "50" ou "12.5").
type Limits struct {
	PerOperationUSD string `yaml:"per_operation_usd"`
	DailyUSD        string `yaml:"daily_usd"`
}

// DataRules fixam a idade maxima do dado de preco.
type DataRules struct {
	MaxAgeSeconds        int `yaml:"max_age_seconds"`
	MaxFutureSkewSeconds int `yaml:"max_future_skew_seconds"`
}

// Authorization fixa por quanto tempo uma aprovacao vale.
type Authorization struct {
	ValiditySeconds int `yaml:"validity_seconds"`
}

// AuditRules fixa a divergencia maxima aceita entre o preco principal e o da
// segunda fonte, em pontos-base (100 bps = 1%).
type AuditRules struct {
	MaxDivergenceBps int `yaml:"max_divergence_bps"`
}

// AuditEnabled diz se a politica exige a conferencia por segunda fonte.
func (p *Policy) AuditEnabled() bool { return p != nil && p.auditTol != nil }

// AuditMaxDivergenceBps devolve a tolerancia (0 quando a auditoria esta desligada).
func (p *Policy) AuditMaxDivergenceBps() int64 {
	if !p.AuditEnabled() {
		return 0
	}
	return int64(p.Audit.MaxDivergenceBps)
}

// LoadFile le e valida o arquivo. Qualquer problema e erro: falha rapida.
func LoadFile(path string) (*Policy, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("%w: arquivo acima de %d bytes", ErrInvalid, maxFileBytes)
	}
	return Parse(data)
}

// Parse valida em modo estrito: campo desconhecido, chave duplicada e mais de
// um documento sao erros.
func Parse(data []byte) (*Policy, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: so um documento YAML e permitido", ErrInvalid)
	}
	if err := checkIntegerFields(data); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return &p, nil
}

// intFields sao os campos que devem ser inteiros no YAML, por caminho.
var intFields = [][]string{
	{"schema_version"}, {"version"},
	{"data", "max_age_seconds"}, {"data", "max_future_skew_seconds"},
	{"authorization", "validity_seconds"},
	{"audit", "max_divergence_bps"},
}

// checkIntegerFields recusa numero nao inteiro (50.5, 5e1, 60.0) num campo
// inteiro. O decodificador de YAML trunca em silencio (50.5 viraria 50), e uma
// politica nao pode valer algo diferente do que esta escrita.
func checkIntegerFields(data []byte) error {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return err
	}
	for _, path := range intFields {
		var cur any = raw
		for _, k := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = m[k]
		}
		if cur == nil {
			continue // ausente: a validacao de cada campo decide
		}
		if _, ok := cur.(int); !ok {
			return fmt.Errorf("%s deve ser um numero inteiro", strings.Join(path, "."))
		}
	}
	return nil
}

func (p *Policy) validate() error {
	if p.SchemaVersion != 1 {
		return fmt.Errorf("schema_version %d nao suportada", p.SchemaVersion)
	}
	if !nameRe.MatchString(p.Name) {
		return errors.New("name deve casar [a-z0-9][a-z0-9_-]{0,39}")
	}
	if p.Version < 1 {
		return errors.New("version deve ser >= 1")
	}
	var err error
	if p.perOp, err = parseUSD("limits.per_operation_usd", p.Limits.PerOperationUSD); err != nil {
		return err
	}
	if p.daily, err = parseUSD("limits.daily_usd", p.Limits.DailyUSD); err != nil {
		return err
	}
	if p.daily.Cmp(p.perOp) < 0 {
		return errors.New("limits.daily_usd nao pode ser menor que limits.per_operation_usd")
	}
	if len(p.Assets) == 0 {
		return errors.New("assets nao pode ser vazio")
	}
	p.assetSet = map[string]bool{}
	for _, a := range p.Assets {
		if !symbolRe.MatchString(a) {
			return fmt.Errorf("assets: simbolo invalido %q", a)
		}
		if p.assetSet[a] {
			return fmt.Errorf("assets: %s repetido", a)
		}
		p.assetSet[a] = true
	}
	if len(p.Destinations) == 0 {
		return errors.New("destinations nao pode ser vazio")
	}
	p.destSet = map[string]bool{}
	for _, d := range p.Destinations {
		if !market.ValidPubkey(d) {
			return fmt.Errorf("destinations: %q nao e uma chave publica Solana", d)
		}
		if p.destSet[d] {
			return fmt.Errorf("destinations: %s repetido", d)
		}
		p.destSet[d] = true
	}
	if p.Data.MaxAgeSeconds < 1 || p.Data.MaxAgeSeconds > 3600 {
		return errors.New("data.max_age_seconds fora de 1..3600")
	}
	if p.Data.MaxFutureSkewSeconds < 0 || p.Data.MaxFutureSkewSeconds > 60 {
		return errors.New("data.max_future_skew_seconds fora de 0..60")
	}
	if p.Authorization.ValiditySeconds < 1 || p.Authorization.ValiditySeconds > 3600 {
		return errors.New("authorization.validity_seconds fora de 1..3600")
	}
	if p.Audit != nil {
		if p.Audit.MaxDivergenceBps < 1 || p.Audit.MaxDivergenceBps > 10000 {
			return errors.New("audit.max_divergence_bps fora de 1..10000")
		}
		p.auditTol = big.NewRat(int64(p.Audit.MaxDivergenceBps), 1)
	}
	p.fresh = market.Freshness{
		MaxAge:        time.Duration(p.Data.MaxAgeSeconds) * time.Second,
		MaxFutureSkew: time.Duration(p.Data.MaxFutureSkewSeconds) * time.Second,
	}
	p.validity = time.Duration(p.Authorization.ValiditySeconds) * time.Second
	return p.seal()
}

func parseUSD(field, s string) (*big.Rat, error) {
	if !usdRe.MatchString(s) {
		return nil, fmt.Errorf("%s: %q nao e decimal com ate 6 casas", field, s)
	}
	r, _ := new(big.Rat).SetString(s)
	if r.Sign() <= 0 {
		return nil, fmt.Errorf("%s deve ser maior que zero", field)
	}
	return r, nil
}

// seal calcula o hash do conteudo semantico. Comentarios, ordem de listas e
// formatacao do YAML nao mudam o hash; qualquer valor que muda a decisao muda.
func (p *Policy) seal() error {
	assets := append([]string(nil), p.Assets...)
	dests := append([]string(nil), p.Destinations...)
	sort.Strings(assets)
	sort.Strings(dests)
	toAny := func(in []string) []any {
		out := make([]any, len(in))
		for i, s := range in {
			out[i] = s
		}
		return out
	}
	content := map[string]any{
		"schema_version": int64(p.SchemaVersion),
		"name":           p.Name,
		"version":        int64(p.Version),
		"limits": map[string]any{
			"per_operation_usd": market.FormatUSD(p.perOp, 6),
			"daily_usd":         market.FormatUSD(p.daily, 6),
		},
		"assets":       toAny(assets),
		"destinations": toAny(dests),
		"data": map[string]any{
			"max_age_seconds":         int64(p.Data.MaxAgeSeconds),
			"max_future_skew_seconds": int64(p.Data.MaxFutureSkewSeconds),
		},
		"authorization": map[string]any{"validity_seconds": int64(p.Authorization.ValiditySeconds)},
	}
	// So entra no conteudo quando ligada: politicas sem auditoria mantem o hash
	// que ja foi registrado.
	if p.auditTol != nil {
		content["audit"] = map[string]any{"max_divergence_bps": int64(p.Audit.MaxDivergenceBps)}
	}
	canon, err := evidence.Canonical(content)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canon)
	p.hash = hex.EncodeToString(sum[:])
	return nil
}

// Hash e o SHA-256 (hex) do conteudo semantico da politica.
func (p *Policy) Hash() string { return p.hash }
