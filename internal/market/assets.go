// Package market resolves assets between devnet and mainnet, reads and types
// the Coingecko prices and decides whether the data is fresh. No function here
// uses floating point: prices travel as decimal strings and the arithmetic
// uses math/big.
package market

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"circuitbreaker/internal/evidence"
)

// Stable reason codes (they go into the evidence and the policy).
const (
	ReasonNoCoverage       = "NO_COVERAGE"
	ReasonStaleData        = "STALE_DATA"
	ReasonMissingTimestamp = "MISSING_TIMESTAMP"
	ReasonFutureTimestamp  = "FUTURE_TIMESTAMP"
)

// ErrNoCoverage: the asset is outside the allowlist or Coingecko has no price
// for the equivalent mainnet mint. It becomes BLOCK with reason NO_COVERAGE.
var ErrNoCoverage = errors.New("market: " + ReasonNoCoverage)

// ErrConfig: invalid asset configuration.
var ErrConfig = errors.New("market: invalid asset configuration")

var symbolRe = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)

// Asset links a devnet asset to its mainnet equivalent. Execution happens on
// devnet (DevnetMint); the USD value comes from mainnet (MainnetMint), because
// Coingecko does not index devnet.
//
// Native: native SOL. It has no devnet mint (DevnetMint is empty) and is
// valued through mainnet wrapped SOL.
type Asset struct {
	Symbol      string `json:"symbol"`
	Native      bool   `json:"native"`
	DevnetMint  string `json:"devnet_mint"`
	MainnetMint string `json:"mainnet_mint"`
	Decimals    int    `json:"decimals"`
}

// Registry is the asset allowlist. Immutable once created.
type Registry struct {
	assets   []Asset
	bySymbol map[string]int
	byDevnet map[string]int
	hash     string
}

type registryFile struct {
	SchemaVersion int     `json:"schema_version"`
	Assets        []Asset `json:"assets"`
}

// maxRegistryBytes limits the asset file: configuration never needs more.
const maxRegistryBytes = 1 << 20

// LoadRegistry reads and validates the asset file.
func LoadRegistry(path string) (*Registry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRegistryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if len(data) > maxRegistryBytes {
		return nil, fmt.Errorf("%w: asset file above %d bytes", ErrConfig, maxRegistryBytes)
	}
	return ParseRegistry(data)
}

// ParseRegistry validates in strict mode: an unknown field, a duplicate or a
// mint that is not a Solana public key aborts the start.
func ParseRegistry(data []byte) (*Registry, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f registryFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if f.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: schema_version %d not supported", ErrConfig, f.SchemaVersion)
	}
	if len(f.Assets) == 0 {
		return nil, fmt.Errorf("%w: no assets", ErrConfig)
	}
	r := &Registry{bySymbol: map[string]int{}, byDevnet: map[string]int{}}
	seenMain := map[string]bool{}
	for i, a := range f.Assets {
		if err := a.validate(); err != nil {
			return nil, fmt.Errorf("%w: asset %d (%q): %v", ErrConfig, i, a.Symbol, err)
		}
		if _, dup := r.bySymbol[a.Symbol]; dup {
			return nil, fmt.Errorf("%w: repeated symbol %s", ErrConfig, a.Symbol)
		}
		if seenMain[a.MainnetMint] {
			return nil, fmt.Errorf("%w: repeated mainnet mint in %s", ErrConfig, a.Symbol)
		}
		seenMain[a.MainnetMint] = true
		r.bySymbol[a.Symbol] = i
		if a.DevnetMint != "" {
			if _, dup := r.byDevnet[a.DevnetMint]; dup {
				return nil, fmt.Errorf("%w: repeated devnet mint in %s", ErrConfig, a.Symbol)
			}
			r.byDevnet[a.DevnetMint] = i
		}
		r.assets = append(r.assets, a)
	}
	canon, err := evidence.Canonical(registryAsAny(r.assets))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	sum := sha256.Sum256(canon)
	r.hash = hex.EncodeToString(sum[:])
	return r, nil
}

func (a Asset) validate() error {
	if !symbolRe.MatchString(a.Symbol) {
		return errors.New("symbol must be 1 to 10 uppercase letters or digits")
	}
	if a.Decimals < 0 || a.Decimals > 18 {
		return errors.New("decimals outside 0..18")
	}
	if !validPubkey(a.MainnetMint) {
		return errors.New("mainnet_mint is not a Solana public key")
	}
	if a.Native {
		if a.DevnetMint != "" {
			return errors.New("a native asset has no devnet_mint")
		}
		return nil
	}
	if !validPubkey(a.DevnetMint) {
		return errors.New("devnet_mint is not a Solana public key")
	}
	return nil
}

func registryAsAny(as []Asset) map[string]any {
	list := make([]any, 0, len(as))
	for _, a := range as {
		list = append(list, map[string]any{
			"symbol": a.Symbol, "native": a.Native, "devnet_mint": a.DevnetMint,
			"mainnet_mint": a.MainnetMint, "decimals": int64(a.Decimals),
		})
	}
	return map[string]any{"assets": list}
}

// Hash is the SHA-256 (hex) of the canonical form of the allowlist, to go into
// every evidence record as the version of the asset configuration.
func (r *Registry) Hash() string { return r.hash }

// Assets returns a copy of the list.
func (r *Registry) Assets() []Asset { return append([]Asset(nil), r.assets...) }

// BySymbol resolves by symbol. Outside the list: ErrNoCoverage.
func (r *Registry) BySymbol(sym string) (Asset, error) {
	i, ok := r.bySymbol[sym]
	if !ok {
		return Asset{}, fmt.Errorf("%w: symbol %q is outside the allowlist", ErrNoCoverage, sym)
	}
	return r.assets[i], nil
}

// ByDevnetMint resolves by devnet mint. Outside the list: ErrNoCoverage.
func (r *Registry) ByDevnetMint(mint string) (Asset, error) {
	i, ok := r.byDevnet[mint]
	if !ok {
		return Asset{}, fmt.Errorf("%w: devnet mint is outside the allowlist", ErrNoCoverage)
	}
	return r.assets[i], nil
}
