// Package export builds the evidence bundle of `cbctl export`: for each
// approved decision that became a transfer, the records and the raw Coingecko
// call a third party needs to check the price it was decided on, without
// trusting this database.
//
// Nothing here talks to the network. The bundle repeats the stored bytes of
// each record (the same JSON values, which hash the same whatever the
// indentation), so whoever receives it can re-hash them; it does not vouch for
// them. The gateway key in it is a claim: the reader must bring the key it
// trusts from outside, as `cbctl verify` does with CB_ANCHOR_PUBKEY.
package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

// FormatVersion names the bundle format. A reader must refuse any other.
const FormatVersion = "cb-evidence/1"

const timeLayout = "2006-01-02T15:04:05.000Z"

// Why a decision was left out of the bundle. Every decision in the range is
// either an operation or listed with one of these, so nothing disappears.
const (
	// ReasonNotApproved: BLOCK or any verdict other than APPROVE: no transfer.
	ReasonNotApproved = "not_approved"
	// ReasonNotExecuted: approved, but no transfer was recorded for it.
	ReasonNotExecuted = "not_executed"
	// ReasonExecutionNotBound: the execution record is not bound to this
	// exact decision record.
	ReasonExecutionNotBound = "execution_not_bound"
	// ReasonNotAnchored: the decision has no anchor record.
	ReasonNotAnchored = "not_anchored"
	// ReasonAnchorNotBound: the anchor does not name this decision, its hash
	// or its memo.
	ReasonAnchorNotBound = "anchor_not_bound"
	// ReasonAnchorSigner: the anchor was signed by a key other than the
	// gateway's.
	ReasonAnchorSigner = "anchor_signer"
	// ReasonQuoteMissing: the raw price call the decision points to is not
	// stored, or the decision names none.
	ReasonQuoteMissing = "quote_missing"
)

// Store is what the export reads. *store.Store satisfies it.
type Store interface {
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
	GetEvidenceBytes(ctx context.Context, id string) ([]byte, error)
	GetCall(ctx context.Context, id string) (*coingecko.CallRecord, error)
}

// Bundle is the file `cbctl export` writes.
type Bundle struct {
	Format     string `json:"format"`
	ExportedAt string `json:"exported_at"`
	// GatewayPubkey is the key that signed the anchors. It is a claim of the
	// exporter, not a root of trust.
	GatewayPubkey string      `json:"gateway_pubkey"`
	Operations    []Operation `json:"operations"`
	Skipped       []Skipped   `json:"skipped"`
}

// Operation is one approved decision that became a transfer.
type Operation struct {
	DecisionID string `json:"decision_id"`
	// The records are the stored canonical bytes, repeated as they are.
	Decision       json.RawMessage `json:"decision"`
	DecisionAnchor json.RawMessage `json:"decision_anchor"`
	Execution      json.RawMessage `json:"execution"`
	// ExecutionAnchor is null while the execution is not anchored yet.
	ExecutionAnchor json.RawMessage `json:"execution_anchor"`
	// QuoteCall is the raw call the decision's price came from.
	QuoteCall Call `json:"quote_call"`
}

// Call is a raw Coingecko call, with the body exactly as received.
type Call struct {
	ID        string            `json:"id"`
	Endpoint  string            `json:"endpoint"`
	Params    map[string]string `json:"params"`
	FetchedAt string            `json:"fetched_at"`
	Status    int               `json:"status"`
	// Body is base64 in JSON.
	Body       []byte `json:"body"`
	BodySHA256 string `json:"body_sha256"`
}

// Skipped is a decision that is not in the bundle, and why.
type Skipped struct {
	DecisionID string `json:"decision_id"`
	Reason     string `json:"reason"`
}

// Options selects what to export.
type Options struct {
	// Since keeps decisions created at or after it. Zero keeps all.
	Since time.Time
	// DecisionID keeps only that decision. Empty keeps all.
	DecisionID string
	// Gateway is the public key that must have signed the anchors.
	Gateway string
	// Now stamps exported_at; it defaults to time.Now.
	Now func() time.Time
}

// Build collects the operations. A record that does not verify, or a call
// whose body no longer matches its hash, is an error and not a skip: a
// tampered database must not produce a bundle.
func Build(ctx context.Context, st Store, opt Options) (Bundle, error) {
	gateway, err := solana.PublicKeyFromBase58(strings.TrimSpace(opt.Gateway))
	if err != nil {
		return Bundle{}, errors.New("export: the gateway public key is missing or invalid")
	}
	now := opt.Now
	if now == nil {
		now = time.Now
	}
	bundle := Bundle{
		Format:        FormatVersion,
		ExportedAt:    now().UTC().Format(timeLayout),
		GatewayPubkey: gateway.String(),
		Operations:    []Operation{},
		Skipped:       []Skipped{},
	}

	decisions, err := st.ListEvidenceByTypeSince(ctx, "decision", opt.Since)
	if err != nil {
		return Bundle{}, fmt.Errorf("export: list decisions: %w", err)
	}
	for _, decision := range decisions {
		if opt.DecisionID != "" && decision.ID != opt.DecisionID {
			continue
		}
		operation, reason, err := collect(ctx, st, decision, gateway)
		if err != nil {
			return Bundle{}, err
		}
		if reason != "" {
			bundle.Skipped = append(bundle.Skipped, Skipped{DecisionID: decision.ID, Reason: reason})
			continue
		}
		bundle.Operations = append(bundle.Operations, operation)
	}
	return bundle, nil
}

// Marshal encodes the bundle as indented JSON with a final newline.
func Marshal(b Bundle) ([]byte, error) {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// collect gathers one decision. It returns a reason when the decision cannot
// be exported, and an error when the database does not verify.
func collect(ctx context.Context, st Store, decision *evidence.Record, gateway solana.PublicKey) (Operation, string, error) {
	if str(decision.Body["verdict"]) != "APPROVE" {
		return Operation{}, ReasonNotApproved, nil
	}

	decisionBytes, err := readRecord(ctx, st, decision.ID)
	if err != nil {
		return Operation{}, "", err
	}
	executionBytes, execution, err := readOptional(ctx, st, anchor.ExecutionID(decision.ID))
	if err != nil {
		return Operation{}, "", err
	}
	if execution == nil {
		return Operation{}, ReasonNotExecuted, nil
	}
	if execution.Type != anchor.TypeExecution || str(execution.Body["decision_id"]) != decision.ID || str(execution.Body["decision_hash"]) != decision.Hash {
		return Operation{}, ReasonExecutionNotBound, nil
	}

	anchorBytes, decisionAnchor, err := readOptional(ctx, st, anchor.AnchorID(decision.ID))
	if err != nil {
		return Operation{}, "", err
	}
	if decisionAnchor == nil {
		return Operation{}, ReasonNotAnchored, nil
	}
	if reason := checkAnchor(decisionAnchor, decision, gateway); reason != "" {
		return Operation{}, reason, nil
	}

	call, found, err := readCall(ctx, st, decision)
	if err != nil {
		return Operation{}, "", err
	}
	if !found {
		return Operation{}, ReasonQuoteMissing, nil
	}

	operation := Operation{
		DecisionID:     decision.ID,
		Decision:       decisionBytes,
		DecisionAnchor: anchorBytes,
		Execution:      executionBytes,
		QuoteCall:      call,
	}
	// The execution's own anchor is a bonus: it is kept only when it is sound.
	exeAnchorBytes, exeAnchor, err := readOptional(ctx, st, anchor.AnchorID(execution.ID))
	if err != nil {
		return Operation{}, "", err
	}
	if exeAnchor != nil && checkAnchor(exeAnchor, execution, gateway) == "" {
		operation.ExecutionAnchor = exeAnchorBytes
	}
	return operation, "", nil
}

// checkAnchor says why an anchor record does not belong to rec, or "" when it does.
func checkAnchor(anchorRecord, rec *evidence.Record, gateway solana.PublicKey) string {
	memo, err := anchor.MemoText(rec.Hash, rec.ID)
	body := anchorRecord.Body
	if err != nil || anchorRecord.Type != anchor.TypeAnchor ||
		str(body["anchored_id"]) != rec.ID || str(body["anchored_hash"]) != rec.Hash || str(body["memo"]) != memo {
		return ReasonAnchorNotBound
	}
	if str(body["signer"]) != gateway.String() {
		return ReasonAnchorSigner
	}
	return ""
}

// readCall reads the raw price call of a decision. found is false when the
// decision names none or the call is not stored.
func readCall(ctx context.Context, st Store, decision *evidence.Record) (Call, bool, error) {
	valuation, _ := decision.Body["valuation"].(map[string]any)
	id := str(valuation["quote_call_id"])
	if id == "" {
		return Call{}, false, nil
	}
	record, err := st.GetCall(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return Call{}, false, nil
	}
	if err != nil {
		return Call{}, false, fmt.Errorf("export: call %s: %w", id, err)
	}
	return Call{
		ID:         record.ID,
		Endpoint:   record.Endpoint,
		Params:     record.Params,
		FetchedAt:  record.FetchedAt.UTC().Format(timeLayout),
		Status:     record.Status,
		Body:       record.Body,
		BodySHA256: record.BodySHA256,
	}, true, nil
}

// readRecord returns the stored bytes of a record that must exist and verify.
func readRecord(ctx context.Context, st Store, id string) (json.RawMessage, error) {
	data, err := st.GetEvidenceBytes(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("export: read %s: %w", id, err)
	}
	if _, err := evidence.ParseAndVerify(data); err != nil {
		return nil, fmt.Errorf("export: record %s does not verify: %w", id, err)
	}
	return data, nil
}

// readOptional is readRecord for a record that may not exist.
func readOptional(ctx context.Context, st Store, id string) (json.RawMessage, *evidence.Record, error) {
	data, err := st.GetEvidenceBytes(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("export: read %s: %w", id, err)
	}
	record, err := evidence.ParseAndVerify(data)
	if err != nil {
		return nil, nil, fmt.Errorf("export: record %s does not verify: %w", id, err)
	}
	return data, record, nil
}

func str(v any) string { s, _ := v.(string); return s }
