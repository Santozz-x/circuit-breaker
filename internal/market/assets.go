// Package market resolve ativos entre devnet e mainnet, le e tipa os precos
// da Coingecko e decide se o dado esta fresco. Nenhuma funcao aqui usa ponto
// flutuante: precos viajam como string decimal e as contas usam math/big.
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

// Codigos de motivo estaveis (entram na evidencia e na politica).
const (
	ReasonNoCoverage       = "NO_COVERAGE"
	ReasonStaleData        = "STALE_DATA"
	ReasonMissingTimestamp = "MISSING_TIMESTAMP"
	ReasonFutureTimestamp  = "FUTURE_TIMESTAMP"
)

// ErrNoCoverage: o ativo esta fora da allowlist ou a Coingecko nao tem preco
// para o mint equivalente de mainnet. Vira BLOCK com motivo NO_COVERAGE.
var ErrNoCoverage = errors.New("market: " + ReasonNoCoverage)

// ErrConfig: configuracao de ativos invalida.
var ErrConfig = errors.New("market: configuracao de ativos invalida")

var symbolRe = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)

// Asset liga um ativo da devnet ao seu equivalente de mainnet. A execucao
// acontece na devnet (DevnetMint); o valor em USD vem da mainnet
// (MainnetMint), porque a Coingecko nao indexa a devnet.
//
// Native: SOL nativo. Nao tem mint na devnet (DevnetMint vazio) e e valorado
// pelo wrapped SOL de mainnet.
type Asset struct {
	Symbol      string `json:"symbol"`
	Native      bool   `json:"native"`
	DevnetMint  string `json:"devnet_mint"`
	MainnetMint string `json:"mainnet_mint"`
	Decimals    int    `json:"decimals"`
}

// Registry e a allowlist de ativos. Imutavel depois de criada.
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

// maxRegistryBytes limita o arquivo de ativos: configuracao nunca precisa de mais.
const maxRegistryBytes = 1 << 20

// LoadRegistry le e valida o arquivo de ativos.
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
		return nil, fmt.Errorf("%w: arquivo de ativos acima de %d bytes", ErrConfig, maxRegistryBytes)
	}
	return ParseRegistry(data)
}

// ParseRegistry valida em modo estrito: campo desconhecido, duplicata ou mint
// que nao e chave publica Solana derrubam a subida.
func ParseRegistry(data []byte) (*Registry, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f registryFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if f.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: schema_version %d nao suportada", ErrConfig, f.SchemaVersion)
	}
	if len(f.Assets) == 0 {
		return nil, fmt.Errorf("%w: nenhum ativo", ErrConfig)
	}
	r := &Registry{bySymbol: map[string]int{}, byDevnet: map[string]int{}}
	seenMain := map[string]bool{}
	for i, a := range f.Assets {
		if err := a.validate(); err != nil {
			return nil, fmt.Errorf("%w: ativo %d (%q): %v", ErrConfig, i, a.Symbol, err)
		}
		if _, dup := r.bySymbol[a.Symbol]; dup {
			return nil, fmt.Errorf("%w: simbolo repetido %s", ErrConfig, a.Symbol)
		}
		if seenMain[a.MainnetMint] {
			return nil, fmt.Errorf("%w: mint de mainnet repetido em %s", ErrConfig, a.Symbol)
		}
		seenMain[a.MainnetMint] = true
		r.bySymbol[a.Symbol] = i
		if a.DevnetMint != "" {
			if _, dup := r.byDevnet[a.DevnetMint]; dup {
				return nil, fmt.Errorf("%w: mint de devnet repetido em %s", ErrConfig, a.Symbol)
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
		return errors.New("simbolo deve ter 1 a 10 letras maiusculas ou digitos")
	}
	if a.Decimals < 0 || a.Decimals > 18 {
		return errors.New("decimals fora de 0..18")
	}
	if !validPubkey(a.MainnetMint) {
		return errors.New("mainnet_mint nao e uma chave publica Solana")
	}
	if a.Native {
		if a.DevnetMint != "" {
			return errors.New("ativo nativo nao tem devnet_mint")
		}
		return nil
	}
	if !validPubkey(a.DevnetMint) {
		return errors.New("devnet_mint nao e uma chave publica Solana")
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

// Hash e o SHA-256 (hex) da forma canonica da allowlist, para entrar em cada
// registro de evidencia como versao da configuracao de ativos.
func (r *Registry) Hash() string { return r.hash }

// Assets devolve uma copia da lista.
func (r *Registry) Assets() []Asset { return append([]Asset(nil), r.assets...) }

// BySymbol resolve pelo simbolo. Fora da lista: ErrNoCoverage.
func (r *Registry) BySymbol(sym string) (Asset, error) {
	i, ok := r.bySymbol[sym]
	if !ok {
		return Asset{}, fmt.Errorf("%w: simbolo %q fora da allowlist", ErrNoCoverage, sym)
	}
	return r.assets[i], nil
}

// ByDevnetMint resolve pelo mint da devnet. Fora da lista: ErrNoCoverage.
func (r *Registry) ByDevnetMint(mint string) (Asset, error) {
	i, ok := r.byDevnet[mint]
	if !ok {
		return Asset{}, fmt.Errorf("%w: mint de devnet fora da allowlist", ErrNoCoverage)
	}
	return r.assets[i], nil
}
