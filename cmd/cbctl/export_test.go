package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	hexenc "encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

// seedOperation stores an approved, anchored and executed decision, signed by
// the gateway key of the environment.
func (e *env) seedOperation(name string, at time.Time) {
	e.t.Helper()
	st, err := store.Open(e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	put := func(id, typ string, body map[string]any) *evidence.Record {
		rec, err := evidence.New(id, typ, at, "", body)
		if err != nil {
			e.t.Fatal(err)
		}
		if err := st.AppendEvidence(ctx, rec); err != nil {
			e.t.Fatal(err)
		}
		return rec
	}
	body := []byte(`{"So11111111111111111111111111111111111111112":{"usd":61.11,"last_updated_at":1796845924}}`)
	sum := sha256.Sum256(body)
	if err := st.RecordCall(ctx, coingecko.CallRecord{ID: "cg_" + name, Endpoint: "/simple/token_price/solana", Params: map[string]string{"vs_currencies": "usd"},
		FetchedAt: at, Status: 200, Attempts: 1, Body: body, BodySHA256: hexenc.EncodeToString(sum[:])}); err != nil {
		e.t.Fatal(err)
	}
	decision := put("dec_"+name, "decision", map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_" + name}})
	memo, _ := anchor.MemoText(decision.Hash, decision.ID)
	put(anchor.AnchorID(decision.ID), "anchor", map[string]any{"anchored_id": decision.ID, "anchored_hash": decision.Hash, "memo": memo, "signer": e.key.PublicKey().String()})
	put(anchor.ExecutionID(decision.ID), "execution", map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash})
}

type exported struct {
	Format        string `json:"format"`
	GatewayPubkey string `json:"gateway_pubkey"`
	Operations    []struct {
		DecisionID string `json:"decision_id"`
	} `json:"operations"`
	Skipped []struct {
		DecisionID string `json:"decision_id"`
		Reason     string `json:"reason"`
	} `json:"skipped"`
}

func readExport(t *testing.T, path string) exported {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out exported
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("not json: %v\n%s", err, data)
	}
	return out
}

func TestExportWritesTheBundleAndSaysWhatItDid(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	path := filepath.Join(e.dir, "bundle.json")

	code, out := e.run("export", "--out", path)
	if code != 0 || !strings.Contains(out, "operations exported: 1") || !strings.Contains(out, "decisions left out: 0") {
		t.Fatalf("export: %d\n%s", code, out)
	}
	bundle := readExport(t, path)
	if bundle.Format != "cb-evidence/1" || bundle.GatewayPubkey != e.key.PublicKey().String() || len(bundle.Operations) != 1 || bundle.Operations[0].DecisionID != "dec_a" {
		t.Fatalf("bundle = %+v", bundle)
	}
	if info, _ := os.Stat(path); info.Mode().Perm()&0o022 != 0 {
		t.Fatalf("mode = %v: the bundle must not be writable by others", info.Mode())
	}
}

func TestExportNeverOverwritesWithoutForce(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	path := filepath.Join(e.dir, "bundle.json")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code, out := e.run("export", "--out", path); code == 0 || !strings.Contains(out, "already exists") {
		t.Fatalf("overwrote a file: %d\n%s", code, out)
	}
	if data, _ := os.ReadFile(path); string(data) != "keep me" {
		t.Fatalf("the file was changed: %s", data)
	}
	if code, out := e.run("export", "--out", path, "--force"); code != 0 {
		t.Fatalf("--force: %d\n%s", code, out)
	}
	if bundle := readExport(t, path); len(bundle.Operations) != 1 {
		t.Fatalf("bundle = %+v", bundle)
	}
}

func TestExportDefaultsToEvidenceBundleJSONInTheCurrentDirectory(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	t.Chdir(e.dir)
	if code, out := e.run("export"); code != 0 {
		t.Fatalf("export: %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "evidence-bundle.json")); err != nil {
		t.Fatal(err)
	}
}

func TestExportSinceAndDecisionNarrowIt(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("old", time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC))
	e.seedOperation("new", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))

	one := filepath.Join(e.dir, "since.json")
	if code, out := e.run("export", "--out", one, "--since", "2026-12-09"); code != 0 {
		t.Fatalf("since date: %d\n%s", code, out)
	}
	if b := readExport(t, one); len(b.Operations) != 1 || b.Operations[0].DecisionID != "dec_new" {
		t.Fatalf("since date: %+v", b)
	}
	two := filepath.Join(e.dir, "since-time.json")
	if code, _ := e.run("export", "--out", two, "--since", "2026-12-09T00:00:00Z"); code != 0 {
		t.Fatal("since RFC3339 failed")
	}
	if b := readExport(t, two); len(b.Operations) != 1 {
		t.Fatalf("since RFC3339: %+v", b)
	}
	three := filepath.Join(e.dir, "decision.json")
	if code, out := e.run("export", "--out", three, "--decision", "dec_old"); code != 0 {
		t.Fatalf("decision: %d\n%s", code, out)
	}
	if b := readExport(t, three); len(b.Operations) != 1 || b.Operations[0].DecisionID != "dec_old" {
		t.Fatalf("decision: %+v", b)
	}
}

func TestExportRefusesWhatItCannotDo(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	path := filepath.Join(e.dir, "bundle.json")

	cases := map[string]struct {
		args []string
		edit func()
	}{
		"bad since":       {args: []string{"export", "--out", path, "--since", "yesterday"}},
		"stray argument":  {args: []string{"export", "--out", path, "extra"}},
		"unknown flag":    {args: []string{"export", "--out", path, "--nope"}},
		"no gateway key":  {args: []string{"export", "--out", path}, edit: func() { delete(e.vars, "CB_ANCHOR_PUBKEY") }},
		"bad gateway key": {args: []string{"export", "--out", path}, edit: func() { e.vars["CB_ANCHOR_PUBKEY"] = "nope" }},
		"no database":     {args: []string{"export", "--out", path}, edit: func() { e.vars["CB_DB"] = filepath.Join(e.dir, "missing.db") }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			saved := map[string]string{}
			for k, v := range e.vars {
				saved[k] = v
			}
			defer func() { e.vars = saved }()
			if tc.edit != nil {
				tc.edit()
			}
			if code, out := e.run(tc.args...); code == 0 {
				t.Fatalf("exit 0\n%s", out)
			}
			if _, err := os.Stat(path); err == nil {
				t.Fatal("a file was written")
			}
		})
	}
}

func TestExportOfATamperedDatabaseWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	// The store refuses UPDATE with a trigger, so drop it the way an attacker with the file would.
	db := openRaw(t, e.db)
	for _, stmt := range []string{`DROP TRIGGER evidence_no_update`, `UPDATE evidence SET record = replace(record, '"verdict":"APPROVE"', '"verdict":"APPROVE" ') WHERE id = 'dec_a'`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	path := filepath.Join(e.dir, "bundle.json")
	if code, _ := e.run("export", "--out", path); code == 0 {
		t.Fatal("a tampered database was exported")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a file was written")
	}
}

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestExportListsEveryDecisionItLeftOut(t *testing.T) {
	e := newEnv(t)
	e.seedOperation("a", time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC))
	st, err := store.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := evidence.New("dec_blocked", "decision", time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC), "", map[string]any{"verdict": "BLOCK", "reasons": []any{"STALE_DATA"}})
	if err := st.AppendEvidence(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	st.Close()

	path := filepath.Join(e.dir, "bundle.json")
	code, out := e.run("export", "--out", path)
	if code != 0 || !strings.Contains(out, "decisions left out: 1") || !strings.Contains(out, "dec_blocked: not_approved") {
		t.Fatalf("export: %d\n%s", code, out)
	}
	if b := readExport(t, path); len(b.Skipped) != 1 || b.Skipped[0].Reason != "not_approved" {
		t.Fatalf("bundle = %+v", b)
	}
}
