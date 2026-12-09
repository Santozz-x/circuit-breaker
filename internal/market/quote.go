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

// Price sources.
const (
	SourceSimple  = "coingecko_simple_token_price"
	SourceOnchain = "coingecko_onchain_token_price"
	SourcePool    = "coingecko_onchain_pool_price"
)

const (
	pathSimple  = "/simple/token_price/solana"
	pathOnchain = "/onchain/simple/networks/solana/token_price/"
	pathPool    = "/onchain/networks/solana/pools/"
)

// ErrBadResponse: the Coingecko response does not have the expected format.
var ErrBadResponse = errors.New("market: Coingecko response does not have the expected format")

// Quote is a USD price of a MAINNET mint, with the timestamp from each point
// of view: SourceTime is what the source says (nil when it does not report
// one) and ObservedAt is when we received the response. The two never mix.
type Quote struct {
	Source      string
	MainnetMint string
	PriceUSD    string     // decimal literal exactly as received, validated
	SourceTime  *time.Time // /simple carries last_updated_at; onchain carries nothing
	ObservedAt  time.Time
	CallID      string // ID of the raw record that produced the price
	Pool        string // pool address, only for SourcePool
}

// Getter is what the fetch needs from the client (makes testing easier).
type Getter interface {
	Get(ctx context.Context, endpoint string, params map[string]string) (*coingecko.CallRecord, error)
}

// SimplePrice queries /simple/token_price/solana for the mainnet mint.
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

// OnchainPrice queries the onchain price (aggregated from pools) of the same mint.
func OnchainPrice(ctx context.Context, g Getter, a Asset) (*Quote, error) {
	rec, err := g.Get(ctx, pathOnchain+a.MainnetMint, nil)
	if err != nil {
		return nil, err
	}
	return ParseOnchain(rec, a.MainnetMint)
}

// PoolPrice queries the price of the asset in one pool.
func PoolPrice(ctx context.Context, g Getter, a Asset, pool string) (*Quote, error) {
	rec, err := g.Get(ctx, pathPool+pool, nil)
	if err != nil {
		return nil, err
	}
	return ParsePool(rec, pool, a.MainnetMint)
}

// ParsePool reads the price of the base token from a pool response. The answer
// must be about the pinned pool and its base token must be the asset's mint: a
// pool of something else can never price the asset. The pool carries no price
// timestamp; SourceTime stays nil.
func ParsePool(rec *coingecko.CallRecord, pool, mint string) (*Quote, error) {
	if rec.Status != 200 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrBadResponse, rec.Status)
	}
	var top struct {
		Data struct {
			Attributes struct {
				Address string `json:"address"`
				Price   string `json:"base_token_price_usd"`
			} `json:"attributes"`
			Relationships struct {
				Base struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"base_token"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := decodeUseNumber(rec.Body, &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadResponse, err)
	}
	if top.Data.Attributes.Address != pool || top.Data.Relationships.Base.Data.ID != "solana_"+mint {
		return nil, fmt.Errorf("%w: the answer is not about the pinned pool of the asset", ErrBadResponse)
	}
	price, ok := validPrice(top.Data.Attributes.Price)
	if !ok {
		return nil, fmt.Errorf("%w: invalid price", ErrBadResponse)
	}
	return &Quote{Source: SourcePool, MainnetMint: mint, PriceUSD: price, ObservedAt: rec.FetchedAt, CallID: rec.ID, Pool: pool}, nil
}

// ParseSimple reads the /simple/token_price response. A missing mint (or one
// without a price) is ErrNoCoverage: the API answers 200 with an empty object
// in that case.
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
		return nil, fmt.Errorf("%w: mint %s has no price on Coingecko", ErrNoCoverage, mint)
	}
	raw, present := entry["usd"]
	if !present || raw == nil {
		return nil, fmt.Errorf("%w: mint %s has no price on Coingecko", ErrNoCoverage, mint)
	}
	n, ok := raw.(json.Number)
	if !ok {
		return nil, fmt.Errorf("%w: usd should be a number", ErrBadResponse)
	}
	q := &Quote{Source: SourceSimple, MainnetMint: mint, ObservedAt: rec.FetchedAt, CallID: rec.ID}
	if q.PriceUSD, ok = validPrice(string(n)); !ok {
		return nil, fmt.Errorf("%w: invalid price", ErrBadResponse)
	}
	if ts, present := entry["last_updated_at"]; present && ts != nil {
		tn, isNum := ts.(json.Number)
		secs, err := tn.Int64()
		if !isNum || err != nil || secs <= 0 {
			return nil, fmt.Errorf("%w: invalid last_updated_at", ErrBadResponse)
		}
		t := time.Unix(secs, 0).UTC()
		q.SourceTime = &t
	}
	return q, nil
}

// ParseOnchain reads the onchain price response. This source does not report
// the price timestamp; SourceTime stays nil on purpose (measured on 2026-12-07).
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
		return nil, fmt.Errorf("%w: no token_prices", ErrBadResponse)
	}
	v, ok := top.Data.Attributes.TokenPrices[mint]
	if !ok || v == nil {
		return nil, fmt.Errorf("%w: mint %s has no price on Coingecko", ErrNoCoverage, mint)
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("%w: onchain price should be a string", ErrBadResponse)
	}
	price, ok := validPrice(s)
	if !ok {
		return nil, fmt.Errorf("%w: invalid price", ErrBadResponse)
	}
	return &Quote{Source: SourceOnchain, MainnetMint: mint, PriceUSD: price, ObservedAt: rec.FetchedAt, CallID: rec.ID}, nil
}

func decodeUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

// priceRe is the JSON decimal number grammar, with an exponent of up to 2
// digits. big.Rat.SetString would also accept fractions ("1/3"), base
// prefixes ("0x10") and huge exponents; a price coming from outside must never
// get past that.
var priceRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,24})(\.[0-9]{1,60})?([eE][+-]?[0-9]{1,2})?$`)

// validPrice only accepts a positive decimal (scientific notation included,
// which the API uses for tiny prices) and returns the literal untouched.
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
