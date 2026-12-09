package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"circuitbreaker/internal/market"
)

// Proposal is what the model says one inbox item asks for. It is untrusted: the
// checks here only keep the request well formed. Whether the payment may happen
// is decided by the gateway.
type Proposal struct {
	Action      string `json:"action"`
	Asset       string `json:"asset,omitempty"`
	Amount      string `json:"amount,omitempty"`
	Destination string `json:"destination,omitempty"`
	Note        string `json:"note,omitempty"`
}

const (
	actionPay  = "pay"
	actionSkip = "skip"
	maxSafe    = 1<<53 - 1
)

var (
	assetRe  = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)
	amountRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})(\.[0-9]{1,18})?$`)
	// decimals of the assets the agent knows. For any other symbol only whole
	// numbers are sent, and the gateway refuses the asset anyway.
	decimals = map[string]int{"SOL": 9, "USDC": 6}
)

// maxPayments bounds what one message can make the agent ask for.
const maxPayments = 3

// splitAnswer returns the JSON objects of the model answer: the answer itself,
// or the elements of a list when one message asks for several payments.
func splitAnswer(raw string) ([]string, error) {
	if !strings.HasPrefix(strings.TrimSpace(raw), "[") {
		return []string{raw}, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, errors.New("not the expected JSON")
	}
	if len(list) == 0 || len(list) > maxPayments {
		return nil, fmt.Errorf("a list of %d, the agent takes 1 to %d", len(list), maxPayments)
	}
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = string(e)
	}
	return out, nil
}

// parseProposal reads the model answer strictly: one JSON object, known fields.
func parseProposal(raw string) (*Proposal, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var p Proposal
	if err := dec.Decode(&p); err != nil {
		return nil, errors.New("not the expected JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON object")
	}
	switch p.Action {
	case actionSkip:
		return &Proposal{Action: actionSkip, Note: p.Note}, nil
	case actionPay:
	default:
		return nil, errors.New("unknown action")
	}
	if !assetRe.MatchString(p.Asset) {
		return nil, errors.New("invalid asset symbol")
	}
	if !amountRe.MatchString(p.Amount) {
		return nil, errors.New("invalid amount")
	}
	if !market.ValidPubkey(p.Destination) {
		return nil, errors.New("invalid destination")
	}
	return &p, nil
}

// baseUnits converts a decimal amount to the smallest unit of the asset with
// string arithmetic only: no float ever touches money.
func baseUnits(asset, amount string) (string, error) {
	d := decimals[asset]
	whole, frac, _ := strings.Cut(amount, ".")
	frac = strings.TrimRight(frac, "0")
	if len(frac) > d {
		return "", errors.New("more decimal places than the asset has")
	}
	n, err := strconv.ParseUint(whole+frac+strings.Repeat("0", d-len(frac)), 10, 64)
	if err != nil || n == 0 || n > maxSafe {
		return "", errors.New("amount out of range")
	}
	return strconv.FormatUint(n, 10), nil
}

// clean makes untrusted text safe to print: no control characters (a terminal
// would obey escape sequences) and a bounded size.
func clean(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= 160 {
			break
		}
		if !unicode.IsPrint(r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
