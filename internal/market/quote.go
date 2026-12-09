package market

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"circuitbreaker/internal/coingecko"
)

// Fontes de preco.
const (
	SourceSimple  = "coingecko_simple_token_price"
	SourceOnchain = "coingecko_onchain_token_price"
)

const (
	pathSimple  = "/simple/token_price/solana"
	pathOnchain = "/onchain/simple/networks/solana/token_price/"
)

// ErrBadResponse: a resposta da Coingecko nao tem o formato esperado.
var ErrBadResponse = errors.New("market: resposta da Coingecko fora do formato esperado")

// Quote e um preco em USD de um mint de MAINNET, com o instante de cada ponto
// de vista: SourceTime e o que a fonte diz (nil quando ela nao informa) e
// ObservedAt e quando nos recebemos a resposta. Os dois nunca se misturam.
type Quote struct {
	Source      string
	MainnetMint string
	PriceUSD    string     // literal decimal exatamente como veio, validado
	SourceTime  *time.Time // /simple traz last_updated_at; o onchain nao traz nada
	ObservedAt  time.Time
	CallID      string // ID do registro bruto que originou o preco
}

// Getter e o que o fetch precisa do cliente (facilita teste).
type Getter interface {
	Get(ctx context.Context, endpoint string, params map[string]string) (*coingecko.CallRecord, error)
}

// SimplePrice consulta /simple/token_price/solana para o mint de mainnet.
func SimplePrice(ctx context.Context, g Getter, a Asset) (*Quote, error) {
	rec, err := g.Get(ctx, pathSimple, map[string]string{
		"contract_addresses":      a.MainnetMint,
		"vs_currencies":           "usd",
		"include_last_updated_at": "true",
	})
	if err != nil {
		return nil, err
	}
	return ParseSimple(rec, a.MainnetMint)
}

// OnchainPrice consulta o preco onchain (agregado de pools) do mesmo mint.
func OnchainPrice(ctx context.Context, g Getter, a Asset) (*Quote, error) {
	rec, err := g.Get(ctx, pathOnchain+a.MainnetMint, nil)
	if err != nil {
		return nil, err
	}
	return ParseOnchain(rec, a.MainnetMint)
}

// ParseSimple le a resposta de /simple/token_price. Mint ausente (ou sem
// preco) e ErrNoCoverage: a API responde 200 com objeto vazio nesse caso.
func ParseSimple(rec *coingecko.CallRecord, mint string) (*Quote, error) {
	if rec.Status != 200 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrBadResponse, rec.Status)
	}
	var top map[string]map[string]any
	if err := decodeUseNumber(rec.Body, &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadResponse, err)
	}
	entry, ok := top[mint]
	if !ok {
		return nil, fmt.Errorf("%w: mint %s sem preco na Coingecko", ErrNoCoverage, mint)
	}
	raw, present := entry["usd"]
	if !present || raw == nil {
		return nil, fmt.Errorf("%w: mint %s sem preco na Coingecko", ErrNoCoverage, mint)
	}
	n, ok := raw.(json.Number)
	if !ok {
		return nil, fmt.Errorf("%w: usd deveria ser numero", ErrBadResponse)
	}
	q := &Quote{Source: SourceSimple, MainnetMint: mint, ObservedAt: rec.FetchedAt, CallID: rec.ID}
	if q.PriceUSD, ok = validPrice(string(n)); !ok {
		return nil, fmt.Errorf("%w: preco invalido", ErrBadResponse)
	}
	if ts, present := entry["last_updated_at"]; present && ts != nil {
		tn, isNum := ts.(json.Number)
		secs, err := tn.Int64()
		if !isNum || err != nil || secs <= 0 {
			return nil, fmt.Errorf("%w: last_updated_at invalido", ErrBadResponse)
		}
		t := time.Unix(secs, 0).UTC()
		q.SourceTime = &t
	}
	return q, nil
}

// ParseOnchain le a resposta do preco onchain. Esta fonte nao informa o
// instante do preco; SourceTime fica nil de proposito (medido em 2026-12-07).
func ParseOnchain(rec *coingecko.CallRecord, mint string) (*Quote, error) {
	if rec.Status != 200 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrBadResponse, rec.Status)
	}
	var top struct {
		Data struct {
			Attributes struct {
				TokenPrices map[string]any `json:"token_prices"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := decodeUseNumber(rec.Body, &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadResponse, err)
	}
	if top.Data.Attributes.TokenPrices == nil {
		return nil, fmt.Errorf("%w: sem token_prices", ErrBadResponse)
	}
	v, ok := top.Data.Attributes.TokenPrices[mint]
	if !ok || v == nil {
		return nil, fmt.Errorf("%w: mint %s sem preco na Coingecko", ErrNoCoverage, mint)
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("%w: preco onchain deveria ser string", ErrBadResponse)
	}
	price, ok := validPrice(s)
	if !ok {
		return nil, fmt.Errorf("%w: preco invalido", ErrBadResponse)
	}
	return &Quote{Source: SourceOnchain, MainnetMint: mint, PriceUSD: price, ObservedAt: rec.FetchedAt, CallID: rec.ID}, nil
}

func decodeUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

// priceRe e a gramatica de numero decimal do JSON, com expoente de ate 2
// digitos. big.Rat.SetString aceitaria tambem fracao ("1/3"), prefixos de base
// ("0x10") e expoentes gigantes; preco vindo de fora nunca pode passar disso.
var priceRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,24})(\.[0-9]{1,60})?([eE][+-]?[0-9]{1,2})?$`)

// validPrice aceita so decimal positivo (inclusive notacao cientifica, que a
// API usa para precos minusculos) e devolve o literal intacto.
func validPrice(s string) (string, bool) {
	if !priceRe.MatchString(s) {
		return "", false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return "", false
	}
	return s, true
}
