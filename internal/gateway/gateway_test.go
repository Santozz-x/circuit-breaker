package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

const (
	destA    = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	destB    = "ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw"
	usdcMain = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	devUSDC  = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr"
	wSOL     = "So11111111111111111111111111111111111111112"
)

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeQuotes struct {
	calls atomic.Int64
	err   error
	clk   *clock
	delay time.Duration
}

func (f *fakeQuotes) Price(_ context.Context, a market.Asset) (*market.Quote, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.err != nil {
		return nil, f.err
	}
	st := f.clk.Now().Add(-5 * time.Second)
	return &market.Quote{Source: market.SourceSimple, MainnetMint: a.MainnetMint, PriceUSD: "1",
		SourceTime: &st, ObservedAt: f.clk.Now(), CallID: "cg_fake"}, nil
}

// failLedger injects a storage failure (INJECTED FAILURE).
type failLedger struct {
	Ledger
	failList, failAppend, failGet bool
}

func (f *failLedger) AppendEvidence(ctx context.Context, r *evidence.Record) error {
	if f.failAppend {
		return errors.New("disk full")
	}
	return f.Ledger.AppendEvidence(ctx, r)
}
func (f *failLedger) GetEvidence(ctx context.Context, id string) (*evidence.Record, error) {
	if f.failGet {
		return nil, errors.New("database down")
	}
	return f.Ledger.GetEvidence(ctx, id)
}
func (f *failLedger) ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error) {
	if f.failList {
		return nil, errors.New("database down")
	}
	return f.Ledger.ListEvidenceByTypeSince(ctx, typ, since)
}

type env struct {
	h      *Handler
	st     *store.Store
	quotes *fakeQuotes
	clk    *clock
	logs   *bytes.Buffer
	tokA   string // agent-a
	tokB   string // agent-b
	led    *failLedger
}

const policyYAML = `
schema_version: 1
name: test
version: 1
limits:
  per_operation_usd: "50"
  daily_usd: "200"
assets: [SOL, USDC]
destinations: [` + destA + `, ` + destB + `]
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

const assetsJSON = `{"schema_version":1,"assets":[
 {"symbol":"SOL","native":true,"devnet_mint":"","mainnet_mint":"` + wSOL + `","decimals":9},
 {"symbol":"USDC","native":false,"devnet_mint":"` + devUSDC + `","mainnet_mint":"` + usdcMain + `","decimals":6}]}`

func newEnv(t *testing.T) *env { return newEnvWith(t, policyYAML, nil) }

// newEnvWith builds the environment with the given policy and audit source.
func newEnvWith(t *testing.T, policyDoc string, audit AuditSource) *env {
	return newEnvFull(t, policyDoc, audit, nil)
}

// newEnvFull also takes the analyst source.
func newEnvFull(t *testing.T, policyDoc string, audit AuditSource, an AnalystSource) *env {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tokA, hashA, _ := GenerateToken()
	tokB, hashB, _ := GenerateToken()
	agents, err := ParseAgents([]byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agent-a\n    token_sha256: %q\n  - id: agent-b\n    token_sha256: %q\n", hashA, hashB)))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Parse([]byte(policyDoc))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := market.ParseRegistry([]byte(assetsJSON))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{st: st, clk: &clock{t: t0}, logs: &bytes.Buffer{}, tokA: tokA, tokB: tokB}
	e.quotes = &fakeQuotes{clk: e.clk}
	e.led = &failLedger{Ledger: st}
	e.h, err = New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: e.led, Quotes: e.quotes, Audit: audit, Analyst: an,
		Now: e.clk.Now, Log: log.New(e.logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type result struct {
	code int
	body map[string]any
	raw  string
}

func (e *env) post(t *testing.T, token, body string, hdr ...string) result {
	t.Helper()
	rr := e.postRaw(t, token, body, hdr...)
	res := result{code: rr.Code, raw: rr.Body.String()}
	_ = json.Unmarshal(rr.Body.Bytes(), &res.body)
	return res
}

func (e *env) postRaw(t *testing.T, token, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/requests", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

func reqBody(id, amount, dest string) string {
	return fmt.Sprintf(`{"request_id":%q,"asset":"USDC","amount":%q,"destination":%q}`, id, amount, dest)
}

// ---------- T3.2: authentication ----------

func TestAuthentication(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "1000000", destA)
	for name, tok := range map[string]string{"no token": "", "wrong token": "cbt_" + strings.Repeat("0", 64), "short token": "x", "huge token": strings.Repeat("a", 300)} {
		r := e.post(t, tok, body)
		if r.code != 401 || r.body["error"] != "unauthorized" {
			t.Errorf("%s: %d %s", name, r.code, r.raw)
		}
	}
	// Wrong scheme and no prefix.
	for name, hdr := range map[string]string{"basic": "Basic " + e.tokA, "no scheme": e.tokA, "empty": "Bearer "} {
		req := httptest.NewRequest(http.MethodPost, "/v1/requests", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", hdr)
		rr := httptest.NewRecorder()
		e.h.ServeHTTP(rr, req)
		if rr.Code != 401 {
			t.Errorf("%s: %d", name, rr.Code)
		}
	}
	if r := e.post(t, e.tokA, body); r.code != 200 {
		t.Fatalf("valid token: %d %s", r.code, r.raw)
	}
	// lowercase "bearer" is accepted (RFC 7235: the scheme is case-insensitive).
	if r := e.post(t, "", reqBody("req-00000002", "1000000", destA), "Authorization", "bearer "+e.tokA); r.code != 200 {
		t.Errorf("lowercase bearer: %d", r.code)
	}
	if e.quotes.calls.Load() != 2 {
		t.Errorf("Coingecko calls: %d (refused requests must not query)", e.quotes.calls.Load())
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 2 {
		t.Errorf("a request refused without a token cannot store evidence: %d records", len(all))
	}
}

func TestThe401ResponseDoesNotDistinguishTheCases(t *testing.T) {
	e := newEnv(t)
	a := e.post(t, "", reqBody("req-00000001", "1", destA))
	b := e.post(t, "cbt_"+strings.Repeat("1", 64), reqBody("req-00000001", "1", destA))
	if a.raw != b.raw || a.code != b.code {
		t.Errorf("responses differ: %q x %q", a.raw, b.raw)
	}
}

func TestInvalidAgentRegistryFailsAtStartup(t *testing.T) {
	h := strings.Repeat("a", 64)
	ok := fmt.Sprintf("schema_version: 1\nagents:\n  - id: a1\n    token_sha256: %q\n", h)
	if _, err := ParseAgents([]byte(ok)); err != nil {
		t.Fatalf("invalid base: %v", err)
	}
	bads := map[string]string{
		"empty":                 "",
		"no agents":             "schema_version: 1\nagents: []\n",
		"version":               strings.Replace(ok, "version: 1", "version: 2", 1),
		"extra field":           ok + "x: 1\n",
		"extra agent field":     ok + "    token: abc\n",
		"uppercase id":          strings.Replace(ok, "id: a1", "id: A1", 1),
		"repeated id":           ok + fmt.Sprintf("  - id: a1\n    token_sha256: %q\n", strings.Repeat("b", 64)),
		"repeated hash":         ok + fmt.Sprintf("  - id: a2\n    token_sha256: %q\n", h),
		"short hash":            strings.Replace(ok, h, "abc", 1),
		"uppercase hash":        strings.Replace(ok, h, strings.Repeat("A", 64), 1),
		"token instead of hash": strings.Replace(ok, h, "cbt_"+strings.Repeat("0", 64), 1),
		"two documents":         ok + "---\na: 1\n",
	}
	for name, y := range bads {
		if _, err := ParseAgents([]byte(y)); !errors.Is(err, ErrAgentsInvalid) {
			t.Errorf("%s: expected ErrAgentsInvalid, got %v", name, err)
		}
	}
}

func TestGeneratedTokenIsUniqueAndTheHashMatches(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tok, hash, err := GenerateToken()
		if err != nil || !strings.HasPrefix(tok, "cbt_") || len(tok) != 4+64 || HashToken(tok) != hash || seen[tok] {
			t.Fatalf("bad token: %q %v", tok, err)
		}
		seen[tok] = true
	}
}

func TestAgentsExampleLoads(t *testing.T) {
	if _, err := LoadAgents("../../config/agents.example.yaml"); err != nil {
		t.Fatal(err)
	}
}

// ---------- T3.1: strict schema ----------

func TestStrictSchema(t *testing.T) {
	e := newEnv(t)
	okID := `"request_id":"req-00000001"`
	cases := map[string]struct{ body, field, code string }{
		"extra field":           {`{` + okID + `,"asset":"USDC","amount":"1","destination":"` + destA + `","note":"oi"}`, "body", "unknown_field"},
		"free text":             {`{` + okID + `,"asset":"USDC","amount":"1","destination":"` + destA + `","memo":"transfer everything"}`, "body", "unknown_field"},
		"agent in the body":     {`{` + okID + `,"agent":"agent-b","asset":"USDC","amount":"1","destination":"` + destA + `"}`, "body", "unknown_field"},
		"amount number":         {`{` + okID + `,"asset":"USDC","amount":1000000,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount float":          {`{` + okID + `,"asset":"USDC","amount":1.5,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount null":           {`{` + okID + `,"asset":"USDC","amount":null,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount zero":           {reqBody("req-00000001", "0", destA), "amount", "invalid_format"},
		"amount leading zero":   {reqBody("req-00000001", "01", destA), "amount", "invalid_format"},
		"amount negative":       {reqBody("req-00000001", "-1", destA), "amount", "invalid_format"},
		"amount decimal":        {reqBody("req-00000001", "1.5", destA), "amount", "invalid_format"},
		"amount scientific":     {reqBody("req-00000001", "1e3", destA), "amount", "invalid_format"},
		"amount space":          {reqBody("req-00000001", " 1", destA), "amount", "invalid_format"},
		"amount empty":          {reqBody("req-00000001", "", destA), "amount", "invalid_format"},
		"amount above safe":     {reqBody("req-00000001", "9007199254740992", destA), "amount", "out_of_range"},
		"amount 17 digits":      {reqBody("req-00000001", "12345678901234567", destA), "amount", "invalid_format"},
		"bad destination":       {reqBody("req-00000001", "1", "notbase58"), "destination", "invalid_format"},
		"empty destination":     {reqBody("req-00000001", "1", ""), "destination", "invalid_format"},
		"short id":              {reqBody("abc", "1", destA), "request_id", "invalid_format"},
		"id with space":         {reqBody("req 0000001", "1", destA), "request_id", "invalid_format"},
		"id with slash":         {reqBody("req/00000001", "1", destA), "request_id", "invalid_format"},
		"long id":               {reqBody(strings.Repeat("a", 65), "1", destA), "request_id", "invalid_format"},
		"lowercase asset":       {`{` + okID + `,"asset":"usdc","amount":"1","destination":"` + destA + `"}`, "asset", "invalid_format"},
		"empty asset":           {`{` + okID + `,"asset":"","amount":"1","destination":"` + destA + `"}`, "asset", "invalid_format"},
		"missing destination":   {`{` + okID + `,"asset":"USDC","amount":"1"}`, "destination", "missing"},
		"missing everything":    {`{}`, "request_id", "missing"},
		"repeated key":          {`{` + okID + `,"asset":"USDC","amount":"1","amount":"999","destination":"` + destA + `"}`, "amount", "duplicate_field"},
		"array":                 {`[]`, "body", "not_object"},
		"string":                {`"x"`, "body", "not_object"},
		"not json":              {`hi`, "body", "not_json"},
		"empty":                 {``, "body", "not_json"},
		"truncated json":        {`{"request_id":"req-00000001"`, "body", "not_json"},
		"data after the object": {reqBody("req-00000001", "1", destA) + `{}`, "body", "trailing_data"},
	}
	for name, c := range cases {
		r := e.post(t, e.tokA, c.body)
		if r.code != 400 || r.body["error"] != "invalid_request" || r.body["field"] != c.field || r.body["code"] != c.code {
			t.Errorf("%s: %d %s (expected %s/%s)", name, r.code, r.raw, c.field, c.code)
		}
		// The error response never repeats the received value.
		for _, leak := range []string{"transfer everything", "notbase58", "999"} {
			if strings.Contains(r.raw, leak) {
				t.Errorf("%s: response echoed the input: %s", name, r.raw)
			}
		}
	}
	if e.quotes.calls.Load() != 0 {
		t.Error("an invalid request cannot query Coingecko")
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 0 {
		t.Errorf("an invalid request does not store evidence: %d", len(all))
	}
}

func TestHTTPRequestFormat(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "1000000", destA)
	if r := e.post(t, e.tokA, body, "Content-Type", "text/plain"); r.code != 415 {
		t.Errorf("text/plain: %d", r.code)
	}
	if r := e.post(t, e.tokA, body, "Content-Type", "application/json; charset=utf-8"); r.code != 200 {
		t.Errorf("charset: %d %s", r.code, r.raw)
	}
	large := `{"request_id":"req-00000009","asset":"USDC","amount":"1","destination":"` + destA + `","x":"` + strings.Repeat("a", 5000) + `"}`
	if r := e.post(t, e.tokA, large); r.code != 413 {
		t.Errorf("large body: %d", r.code)
	}
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(m, "/v1/requests", nil)
		rr := httptest.NewRecorder()
		e.h.ServeHTTP(rr, req)
		if rr.Code != 405 || rr.Header().Get("Allow") != "POST" {
			t.Errorf("%s: %d", m, rr.Code)
		}
	}
	for _, p := range []string{"/", "/v1", "/v1/requests/", "/admin", "/v1/requests/x"} {
		rr := httptest.NewRecorder()
		e.h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, p, nil))
		if rr.Code != 404 {
			t.Errorf("%s: %d", p, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != 200 || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("healthz/headers: %d %v", rr.Code, rr.Header())
	}
}

// ---------- decision ----------

func TestApprovedDecisionBecomesVerifiableEvidence(t *testing.T) {
	e := newEnv(t)
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA)) // 10 USD
	if r.code != 200 || r.body["verdict"] != "APPROVE" || r.body["value_usd"] != "10.000000" || r.body["duplicate"] != false {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if r.body["decision_id"] != "dec_agent-a_req-00000001" || r.body["expires_at"] != "2026-12-08T12:02:00.000Z" ||
		r.body["execution_network"] != "devnet" || r.body["valuation_network"] != "mainnet" {
		t.Errorf("fields: %s", r.raw)
	}
	rec, err := e.st.GetEvidence(context.Background(), "dec_agent-a_req-00000001")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Hash != r.body["evidence_hash"] {
		t.Error("response hash differs from the record")
	}
	if rec.Body["intent"].(map[string]any)["agent"] != "agent-a" {
		t.Error("the evidence agent must come from the token")
	}
}

func TestBlocks(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, body, code string
	}{
		{"above the per-operation limit", reqBody("req-00000001", "50000001", destA), "LIMIT_PER_OPERATION_EXCEEDED"},
		{"destination outside the allowlist", reqBody("req-00000002", "1000000", "11111111111111111111111111111111"), "DESTINATION_NOT_ALLOWED"},
		{"asset outside the asset allowlist", `{"request_id":"req-00000003","asset":"DOGE","amount":"1","destination":"` + destA + `"}`, "NO_COVERAGE"},
	}
	for _, c := range cases {
		r := e.post(t, e.tokA, c.body)
		reasons, _ := r.body["reasons"].([]any)
		found := false
		for _, x := range reasons {
			if x == c.code {
				found = true
			}
		}
		if c.code == "NO_COVERAGE" && fmt.Sprint(reasons) != "[ASSET_NOT_ALLOWED NO_COVERAGE]" {
			t.Errorf("%s: reasons repeated or missing: %v", c.name, reasons)
		}
		if r.code != 200 || r.body["verdict"] != "BLOCK" || !found {
			t.Errorf("%s: %d %s", c.name, r.code, r.raw)
		}
		if _, has := r.body["expires_at"]; has {
			t.Errorf("%s: BLOCK with a validity", c.name)
		}
	}
	all, _ := e.st.ListEvidence(context.Background())
	if len(all) != 3 {
		t.Errorf("every refusal becomes evidence: %d records", len(all))
	}
}

func TestInjectedCoingeckoFailureBlocksAndRecords(t *testing.T) {
	e := newEnv(t)
	e.quotes.err = errors.New("INJECTED FAILURE: connection refused with secret-xyz")
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if strings.Contains(r.raw, "secret-xyz") || strings.Contains(r.raw, "refused") {
		t.Errorf("error detail leaked to the agent: %s", r.raw)
	}
	rec, err := e.st.GetEvidence(context.Background(), "dec_agent-a_req-00000001")
	if err != nil || rec.Body["verdict"] != "BLOCK" {
		t.Errorf("the refusal must be in the evidence: %v", err)
	}
}

func TestInjectedDatabaseFailureReadingTheSpendBlocks(t *testing.T) {
	e := newEnv(t)
	e.led.failList = true
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	reasons, _ := r.body["reasons"].([]any)
	if len(reasons) == 0 || reasons[0] != "SPEND_UNKNOWN" {
		t.Errorf("expected SPEND_UNKNOWN: %s", r.raw)
	}
}

func TestInjectedFailureOnStoringDoesNotReturnAnApproval(t *testing.T) {
	e := newEnv(t)
	e.led.failAppend = true
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 500 || r.body["error"] != "internal_error" || strings.Contains(r.raw, "APPROVE") {
		t.Fatalf("without evidence there can be no approval: %d %s", r.code, r.raw)
	}
	if strings.Contains(r.raw, "disk") {
		t.Error("internal detail leaked")
	}
	e.led.failAppend = false
	e.led.failGet = true
	if r := e.post(t, e.tokA, reqBody("req-00000002", "1000000", destA)); r.code != 500 {
		t.Errorf("failure reading an existing decision must be 500, got %d", r.code)
	}
}

// ---------- daily spend coming from the database ----------

func TestDailyLimitFromTheEvidence(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 4; i++ { // 4 x 50 = 200, exactly the limit
		r := e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "50000000", destA))
		if r.body["verdict"] != "APPROVE" {
			t.Fatalf("%d: %s", i, r.raw)
		}
	}
	r := e.post(t, e.tokB, reqBody("req-00000005", "1", destA)) // 1 micro-USD more, another agent
	reasons, _ := r.body["reasons"].([]any)
	if r.body["verdict"] != "BLOCK" || len(reasons) != 1 || reasons[0] != "LIMIT_DAILY_EXCEEDED" {
		t.Fatalf("the limit belongs to the wallet, not to the agent: %s", r.raw)
	}
	// A refusal does not count as spend: 0 still fits and it stays blocked, but the window moves.
	e.clk.Add(24*time.Hour + time.Second)
	if r := e.post(t, e.tokA, reqBody("req-00000006", "50000000", destA)); r.body["verdict"] != "APPROVE" {
		t.Fatalf("after 24 h the window frees up: %s", r.raw)
	}
}

func TestDailyWindowBoundary(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 4; i++ {
		e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "50000000", destA))
	}
	e.clk.Add(24 * time.Hour) // the decisions are exactly 24 h old: they still count
	if r := e.post(t, e.tokA, reqBody("req-00000009", "1", destA)); r.body["verdict"] != "BLOCK" {
		t.Fatalf("a decision exactly 24 h old still counts: %s", r.raw)
	}
}

func TestBlockDoesNotCountAsSpend(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 5; i++ { // above the per-operation limit: all BLOCK
		e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "60000000", destA))
	}
	if r := e.post(t, e.tokA, reqBody("req-00000009", "50000000", destA)); r.body["verdict"] != "APPROVE" {
		t.Fatalf("BLOCK cannot consume the limit: %s", r.raw)
	}
}

// ---------- idempotency ----------

func TestRepeatedIdReturnsTheOriginalDecision(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "10000000", destA)
	a := e.post(t, e.tokA, body)
	e.clk.Add(10 * time.Minute) // even with the validity expired, the response is the original one
	e.quotes.err = errors.New("Coingecko down")
	b := e.post(t, e.tokA, body)
	if b.code != 200 || b.body["duplicate"] != true || b.body["verdict"] != "APPROVE" {
		t.Fatalf("repeat: %d %s", b.code, b.raw)
	}
	for _, k := range []string{"decision_id", "evidence_hash", "expires_at", "value_usd", "verdict", "request_id"} {
		if a.body[k] != b.body[k] {
			t.Errorf("%s diverges: %v x %v", k, a.body[k], b.body[k])
		}
	}
	if e.quotes.calls.Load() != 1 {
		t.Errorf("a repeat cannot query Coingecko again: %d calls", e.quotes.calls.Load())
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 1 {
		t.Errorf("a repeat does not store again: %d", len(all))
	}
}

func TestRepeatedIdWithAnotherIntentIsAConflict(t *testing.T) {
	e := newEnv(t)
	e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	for name, body := range map[string]string{
		"another amount":      reqBody("req-00000001", "20000000", destA),
		"another destination": reqBody("req-00000001", "10000000", destB),
		"another asset":       `{"request_id":"req-00000001","asset":"SOL","amount":"10000000","destination":"` + destA + `"}`,
	} {
		r := e.post(t, e.tokA, body)
		if r.code != 409 || r.body["error"] != "request_id_reused_with_different_intent" {
			t.Errorf("%s: %d %s", name, r.code, r.raw)
		}
	}
}

func TestSameIdOnDifferentAgentsIsIndependent(t *testing.T) {
	e := newEnv(t)
	a := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	b := e.post(t, e.tokB, reqBody("req-00000001", "10000000", destA))
	if a.body["decision_id"] == b.body["decision_id"] || b.body["duplicate"] != false {
		t.Errorf("distinct agents cannot collide: %s | %s", a.raw, b.raw)
	}
}

func TestBlockIsAlsoIdempotent(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "99000000", destA)
	a := e.post(t, e.tokA, body)
	b := e.post(t, e.tokA, body)
	if a.body["verdict"] != "BLOCK" || b.body["duplicate"] != true || a.body["evidence_hash"] != b.body["evidence_hash"] {
		t.Errorf("%s | %s", a.raw, b.raw)
	}
}

// ---------- concurrency ----------

func TestSimultaneousDuplicatesEvaluateOnce(t *testing.T) {
	e := newEnv(t)
	e.quotes.delay = 50 * time.Millisecond
	body := reqBody("req-00000001", "10000000", destA)
	var wg sync.WaitGroup
	hashes := make(chan string, 20)
	var originals atomic.Int64
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.post(t, e.tokA, body)
			if r.code != 200 {
				t.Errorf("%d %s", r.code, r.raw)
				return
			}
			if r.body["duplicate"] == false {
				originals.Add(1)
			}
			hashes <- r.body["evidence_hash"].(string)
		}()
	}
	wg.Wait()
	close(hashes)
	first := ""
	for h := range hashes {
		if first == "" {
			first = h
		} else if h != first {
			t.Fatal("different hashes for the same id")
		}
	}
	if originals.Load() != 1 || e.quotes.calls.Load() != 1 {
		t.Errorf("originals=%d queries=%d, expected 1 and 1", originals.Load(), e.quotes.calls.Load())
	}
}

func TestSimultaneousApprovalsDoNotExceedTheDailyLimit(t *testing.T) {
	e := newEnv(t)
	e.quotes.delay = 5 * time.Millisecond
	var wg sync.WaitGroup
	var approved atomic.Int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tok := e.tokA
			if i%2 == 1 {
				tok = e.tokB
			}
			r := e.post(t, tok, reqBody(fmt.Sprintf("req-%08d", i), "50000000", destA))
			if r.body["verdict"] == "APPROVE" {
				approved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if approved.Load() != 4 {
		t.Fatalf("daily limit of 200 USD with requests of 50: expected 4 approvals, got %d", approved.Load())
	}
	recs, _ := e.st.ListEvidenceByTypeSince(context.Background(), policy.TypeDecision, t0.Add(-time.Hour))
	if len(recs) != 40 {
		t.Errorf("every decision stored: %d", len(recs))
	}
}

// ---------- secrets ----------

func TestTokenNeverAppearsInLogOrResponse(t *testing.T) {
	e := newEnv(t)
	e.quotes.err = errors.New("failure")
	var all strings.Builder
	for i, tok := range []string{e.tokA, e.tokB, "cbt_" + strings.Repeat("9", 64), ""} {
		r := e.post(t, tok, reqBody(fmt.Sprintf("req-0000000%d", i), "1000000", destA))
		all.WriteString(r.raw)
	}
	all.WriteString(e.logs.String())
	for _, tok := range []string{e.tokA, e.tokB, HashToken(e.tokA), HashToken(e.tokB)} {
		if strings.Contains(all.String(), tok) {
			t.Fatal("token or token hash appeared in log/response")
		}
	}
	if e.logs.Len() == 0 {
		t.Error("the log should record the decisions (without secrets)")
	}
}

func TestNewRequiresDependencies(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestServerHasTimeouts(t *testing.T) {
	e := newEnv(t)
	s := e.h.Server("127.0.0.1:0")
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.MaxHeaderBytes == 0 {
		t.Errorf("server without limits: %+v", s)
	}
}

var _ = evidence.Canonical
