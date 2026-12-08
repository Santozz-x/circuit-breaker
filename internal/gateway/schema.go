package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"

	"circuitbreaker/internal/market"
)

// maxAmount e o maior inteiro seguro de um numero JSON (2^53-1), o mesmo teto
// da evidencia.
const maxAmount = 1<<53 - 1

var (
	requestIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,63}$`)
	symbolRe    = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)
	amountRe    = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
)

// Request e a solicitacao ja validada. Nao ha campo de texto livre: cada campo
// tem formato fechado. O agente NAO vem no corpo; vem do token.
type Request struct {
	RequestID   string
	Asset       string
	Amount      uint64
	Destination string
}

// schemaError diz qual campo falhou e por que, sem repetir o valor recebido.
type schemaError struct {
	Field string
	Code  string
}

func (e *schemaError) Error() string { return e.Field + ": " + e.Code }

var fields = []string{"request_id", "asset", "amount", "destination"}

// parseRequest le o corpo em modo estrito: um unico objeto JSON, sem chave
// repetida, sem campo extra, todos os campos string e presentes.
func parseRequest(body []byte) (*Request, *schemaError) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, &schemaError{"body", "not_json"}
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, &schemaError{"body", "not_object"}
	}
	vals := map[string]string{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, &schemaError{"body", "not_json"}
		}
		key, _ := kt.(string)
		if !isKnown(key) {
			return nil, &schemaError{"body", "unknown_field"}
		}
		if _, dup := vals[key]; dup {
			return nil, &schemaError{key, "duplicate_field"}
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, &schemaError{"body", "not_json"}
		}
		var s string
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
			return nil, &schemaError{key, "must_be_string"}
		}
		vals[key] = s
	}
	if _, err := dec.Token(); err != nil { // fecha o objeto
		return nil, &schemaError{"body", "not_json"}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, &schemaError{"body", "trailing_data"}
	}
	for _, f := range fields {
		if _, ok := vals[f]; !ok {
			return nil, &schemaError{f, "missing"}
		}
	}
	r := &Request{RequestID: vals["request_id"], Asset: vals["asset"], Destination: vals["destination"]}
	if !requestIDRe.MatchString(r.RequestID) {
		return nil, &schemaError{"request_id", "invalid_format"}
	}
	if !symbolRe.MatchString(r.Asset) {
		return nil, &schemaError{"asset", "invalid_format"}
	}
	if !amountRe.MatchString(vals["amount"]) {
		return nil, &schemaError{"amount", "invalid_format"}
	}
	n, err := strconv.ParseUint(vals["amount"], 10, 64)
	if err != nil || n > maxAmount {
		return nil, &schemaError{"amount", "out_of_range"}
	}
	r.Amount = n
	if !market.ValidPubkey(r.Destination) {
		return nil, &schemaError{"destination", "invalid_format"}
	}
	return r, nil
}

func isKnown(k string) bool {
	for _, f := range fields {
		if f == k {
			return true
		}
	}
	return false
}
