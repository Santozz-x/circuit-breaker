package analyst

import "fmt"

// Fixed evidence ids for facts that are not a raw call.
const (
	IDIntent    = "intent"
	IDAsset     = "asset"
	IDValuation = "valuation"
	IDAudit     = "audit"
	IDPolicy    = "policy"
)

func m(v any) map[string]any { x, _ := v.(map[string]any); return x }

func val(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case nil:
		return "", false
	case fmt.Stringer: // json.Number
		return x.String(), true
	default:
		return fmt.Sprint(x), true
	}
}

// FactsFromBody derives the facts from a decision record body (the same body
// the gateway stores and verify reads back), so there is a single definition of
// what the model was shown. It leaves out everything a requester controls as
// text (request id, agent id) and the daily spend, which changes between the
// moment the model is called and the moment the decision is stored. It ignores
// the "analyst" block itself.
func FactsFromBody(body map[string]any) []Fact {
	var fs []Fact
	add := func(id, field string, v any) {
		if s, ok := val(v); ok && id != "" {
			fs = append(fs, Fact{id, field, s})
		}
	}
	in := m(body["intent"])
	add(IDIntent, "asset", in["asset"])
	add(IDIntent, "amount_base_units", in["amount_base_units"])
	add(IDIntent, "destination", in["destination"])
	as := m(body["asset"])
	add(IDAsset, "symbol", as["symbol"])
	add(IDAsset, "decimals", as["decimals"])
	add(IDAsset, "mainnet_mint", as["mainnet_mint"])
	if v := m(body["valuation"]); v != nil {
		id, _ := val(v["quote_call_id"])
		add(id, "price_usd", v["price_usd"])
		add(id, "source_time", v["source_time"])
		add(id, "observed_at", v["observed_at"])
		add(IDValuation, "value_usd", v["value_usd"])
	}
	if a := m(body["audit"]); a != nil {
		add(IDAudit, "status", a["status"])
		add(IDAudit, "tolerance_bps", a["tolerance_bps"])
		add(IDAudit, "divergence_bps", a["divergence_bps"])
		if id, _ := val(a["second_call_id"]); id != "" {
			add(id, "price_usd", a["second_price_usd"])
		}
	}
	p := m(body["policy"])
	add(IDPolicy, "name", p["name"])
	add(IDPolicy, "version", p["version"])
	add(IDPolicy, "hash", p["hash"])
	return fs
}
