// Package policy loads the policy file and decides, by deterministic rules,
// whether a transfer intent may proceed. Nothing here queries the network, the
// clock or an LLM: everything the decision uses comes in through Inputs.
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

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
)

// ErrInvalid: the policy file is not valid. The start must fail.
var ErrInvalid = errors.New("policy: invalid policy")

const maxFileBytes = 64 << 10

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	symbolRe = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)
	// Plain decimal with at most 6 decimal places: no sign, no scientific notation.
	usdRe = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)
)

// Policy is the validated policy. Exported fields come from the YAML; the rest
// is derived during validation and does not change afterwards.
type Policy struct {
	SchemaVersion int           `yaml:"schema_version"`
	Name          string        `yaml:"name"`
	Version       int           `yaml:"version"`
	Limits        Limits        `yaml:"limits"`
	Assets        []string      `yaml:"assets"`
	Destinations  []string      `yaml:"destinations"`
	Data          DataRules     `yaml:"data"`
	Authorization Authorization `yaml:"authorization"`
	// Audit is optional: absent = no second-source check. When present, the
	// price only counts if the second source agrees (T6.1).
	Audit *AuditRules `yaml:"audit"`
	// Analyst is optional: absent = no LLM review. When required, a decision is
	// only APPROVE if the analyst reviewed it and raised no objection (T6.2).
	Analyst *AnalystRules `yaml:"analyst"`
	// Breaker is optional: absent = no circuit breaker (T4).
	Breaker *BreakerRules `yaml:"breaker"`

	perOp, daily *big.Rat
	auditTol     *big.Rat
	analystReq   bool
	rules        *breaker.Rules
	assetSet     map[string]bool
	destSet      map[string]bool
	fresh        market.Freshness
	validity     time.Duration
	hash         string
}

// Limits are the USD ceilings, as decimal strings (e.g. "50" or "12.5").
type Limits struct {
	PerOperationUSD string `yaml:"per_operation_usd"`
	DailyUSD        string `yaml:"daily_usd"`
}

// DataRules fix the maximum age of the price data.
type DataRules struct {
	MaxAgeSeconds        int `yaml:"max_age_seconds"`
	MaxFutureSkewSeconds int `yaml:"max_future_skew_seconds"`
}

// Authorization fixes how long an approval is valid.
type Authorization struct {
	ValiditySeconds int `yaml:"validity_seconds"`
}

// AuditRules fixes the maximum divergence accepted between the primary price
// and the second source price, in basis points (100 bps = 1%).
type AuditRules struct {
	MaxDivergenceBps int `yaml:"max_divergence_bps"`
	// Pools pins, per asset, the pool whose price is the second source.
	// Absent: the aggregated onchain price of the mint.
	Pools map[string]string `yaml:"pools"`
}

// AuditPools returns a copy of the pinned pools of the audit (may be empty).
func (p *Policy) AuditPools() map[string]string {
	out := map[string]string{}
	if p.AuditEnabled() {
		for k, v := range p.Audit.Pools {
			out[k] = v
		}
	}
	return out
}

func (p *Policy) poolsAsAny() map[string]any {
	out := map[string]any{}
	for k, v := range p.Audit.Pools {
		out[k] = v
	}
	return out
}

// AnalystRules turns the LLM review on. It can only tighten a decision.
type AnalystRules struct {
	Required bool `yaml:"required"`
}

// AnalystRequired says whether the policy requires the analyst review.
func (p *Policy) AnalystRequired() bool { return p != nil && p.analystReq }

// AuditEnabled says whether the policy requires the second-source check.
func (p *Policy) AuditEnabled() bool { return p != nil && p.auditTol != nil }

// AuditMaxDivergenceBps returns the tolerance (0 when the audit is off).
func (p *Policy) AuditMaxDivergenceBps() int64 {
	if !p.AuditEnabled() {
		return 0
	}
	return int64(p.Audit.MaxDivergenceBps)
}

// LoadFile reads and validates the file. Any problem is an error: fail fast.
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
		return nil, fmt.Errorf("%w: file above %d bytes", ErrInvalid, maxFileBytes)
	}
	return Parse(data)
}

// Parse validates in strict mode: an unknown field, a duplicate key and more
// than one document are errors.
func Parse(data []byte) (*Policy, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: only one YAML document is allowed", ErrInvalid)
	}
	if err := checkIntegerFields(data); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return &p, nil
}

// intFields are the fields that must be integers in the YAML, by path.
var intFields = [][]string{
	{"schema_version"}, {"version"},
	{"data", "max_age_seconds"}, {"data", "max_future_skew_seconds"},
	{"authorization", "validity_seconds"},
	{"audit", "max_divergence_bps"},
	{"breaker", "max_data_age_seconds"}, {"breaker", "lookback_seconds"}, {"breaker", "normal_samples_to_close"},
}

// checkIntegerFields refuses a non-integer number (50.5, 5e1, 60.0) in an
// integer field. The YAML decoder truncates silently (50.5 would become 50), and
// a policy cannot be worth something different from what is written.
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
			continue // absent: the validation of each field decides
		}
		if _, ok := cur.(int); !ok {
			return fmt.Errorf("%s must be an integer", strings.Join(path, "."))
		}
	}
	return nil
}

func (p *Policy) validate() error {
	if p.SchemaVersion != 1 {
		return fmt.Errorf("schema_version %d not supported", p.SchemaVersion)
	}
	if !nameRe.MatchString(p.Name) {
		return errors.New("name must match [a-z0-9][a-z0-9_-]{0,39}")
	}
	if p.Version < 1 {
		return errors.New("version must be >= 1")
	}
	var err error
	if p.perOp, err = parseUSD("limits.per_operation_usd", p.Limits.PerOperationUSD); err != nil {
		return err
	}
	if p.daily, err = parseUSD("limits.daily_usd", p.Limits.DailyUSD); err != nil {
		return err
	}
	if p.daily.Cmp(p.perOp) < 0 {
		return errors.New("limits.daily_usd cannot be lower than limits.per_operation_usd")
	}
	if len(p.Assets) == 0 {
		return errors.New("assets cannot be empty")
	}
	p.assetSet = map[string]bool{}
	for _, a := range p.Assets {
		if !symbolRe.MatchString(a) {
			return fmt.Errorf("assets: invalid symbol %q", a)
		}
		if p.assetSet[a] {
			return fmt.Errorf("assets: %s repeated", a)
		}
		p.assetSet[a] = true
	}
	if len(p.Destinations) == 0 {
		return errors.New("destinations cannot be empty")
	}
	p.destSet = map[string]bool{}
	for _, d := range p.Destinations {
		if !market.ValidPubkey(d) {
			return fmt.Errorf("destinations: %q is not a Solana public key", d)
		}
		if p.destSet[d] {
			return fmt.Errorf("destinations: %s repeated", d)
		}
		p.destSet[d] = true
	}
	if p.Data.MaxAgeSeconds < 1 || p.Data.MaxAgeSeconds > 3600 {
		return errors.New("data.max_age_seconds outside 1..3600")
	}
	if p.Data.MaxFutureSkewSeconds < 0 || p.Data.MaxFutureSkewSeconds > 60 {
		return errors.New("data.max_future_skew_seconds outside 0..60")
	}
	if p.Authorization.ValiditySeconds < 1 || p.Authorization.ValiditySeconds > 3600 {
		return errors.New("authorization.validity_seconds outside 1..3600")
	}
	if p.Audit != nil {
		if p.Audit.MaxDivergenceBps < 1 || p.Audit.MaxDivergenceBps > 10000 {
			return errors.New("audit.max_divergence_bps outside 1..10000")
		}
		p.auditTol = big.NewRat(int64(p.Audit.MaxDivergenceBps), 1)
		if p.Audit.Pools != nil {
			if err := p.checkPools("audit.pools", p.Audit.Pools); err != nil {
				return err
			}
		}
	}
	p.analystReq = p.Analyst != nil && p.Analyst.Required
	if err := p.validateBreaker(); err != nil {
		return err
	}
	p.fresh = market.Freshness{
		MaxAge:        time.Duration(p.Data.MaxAgeSeconds) * time.Second,
		MaxFutureSkew: time.Duration(p.Data.MaxFutureSkewSeconds) * time.Second,
	}
	p.validity = time.Duration(p.Authorization.ValiditySeconds) * time.Second
	return p.seal()
}

// checkPools requires exactly one pool address for each policy asset.
func (p *Policy) checkPools(field string, pools map[string]string) error {
	for _, a := range p.Assets {
		if !market.ValidPubkey(pools[a]) {
			return fmt.Errorf("%s: asset %s needs the address of its pool", field, a)
		}
	}
	for a := range pools {
		if !p.assetSet[a] {
			return fmt.Errorf("%s: %s is not a policy asset", field, a)
		}
	}
	return nil
}

func parseUSD(field, s string) (*big.Rat, error) {
	if !usdRe.MatchString(s) {
		return nil, fmt.Errorf("%s: %q is not a decimal with up to 6 places", field, s)
	}
	r, _ := new(big.Rat).SetString(s)
	if r.Sign() <= 0 {
		return nil, fmt.Errorf("%s must be greater than zero", field)
	}
	return r, nil
}

// seal computes the hash of the semantic content. YAML comments, list order
// and formatting do not change the hash; any value that changes the decision does.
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
	// Only enters the content when enabled: policies without audit keep the hash
	// that was already registered.
	if p.auditTol != nil {
		au := map[string]any{"max_divergence_bps": int64(p.Audit.MaxDivergenceBps)}
		if len(p.Audit.Pools) > 0 {
			au["pools"] = p.poolsAsAny()
		}
		content["audit"] = au
	}
	// Same rule for the analyst: policies without it keep their hash.
	if p.analystReq {
		content["analyst"] = map[string]any{"required": true}
	}
	if p.rules != nil {
		content["breaker"] = p.rules.Map()
	}
	canon, err := evidence.Canonical(content)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canon)
	p.hash = hex.EncodeToString(sum[:])
	return nil
}

// Hash is the SHA-256 (hex) of the semantic content of the policy.
func (p *Policy) Hash() string { return p.hash }
