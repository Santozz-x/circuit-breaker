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

// failLedger injeta falha no armazenamento (FALHA INJETADA).
type failLedger struct {
	Ledger
	failList, failAppend, failGet bool
}

func (f *failLedger) AppendEvidence(ctx context.Context, r *evidence.Record) error {
	if f.failAppend {
		return errors.New("disco cheio")
	}
	return f.Ledger.AppendEvidence(ctx, r)
}
func (f *failLedger) GetEvidence(ctx context.Context, id string) (*evidence.Record, error) {
	if f.failGet {
		return nil, errors.New("banco fora")
	}
	return f.Ledger.GetEvidence(ctx, id)
}
func (f *failLedger) ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error) {
	if f.failList {
		return nil, errors.New("banco fora")
	}
	return f.Ledger.ListEvidenceByTypeSince(ctx, typ, since)
}

type env struct {
	h      *Handler
	st     *store.Store
	quotes *fakeQuotes
	clk    *clock
	logs   *bytes.Buffer
	tokA   string // agente-a
	tokB   string // agente-b
	led    *failLedger
}

const policyYAML = `
schema_version: 1
name: teste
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

// newEnvWith monta o ambiente com uma politica e uma fonte de auditoria dadas.
func newEnvWith(t *testing.T, policyDoc string, audit AuditSource) *env {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tokA, hashA, _ := GenerateToken()
	tokB, hashB, _ := GenerateToken()
	agents, err := ParseAgents([]byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agente-a\n    token_sha256: %q\n  - id: agente-b\n    token_sha256: %q\n", hashA, hashB)))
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
	e.h, err = New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: e.led, Quotes: e.quotes, Audit: audit,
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

// ---------- T3.2: autenticacao ----------

func TestAutenticacao(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "1000000", destA)
	for nome, tok := range map[string]string{"sem token": "", "token errado": "cbt_" + strings.Repeat("0", 64), "token curto": "x", "token enorme": strings.Repeat("a", 300)} {
		r := e.post(t, tok, body)
		if r.code != 401 || r.body["error"] != "unauthorized" {
			t.Errorf("%s: %d %s", nome, r.code, r.raw)
		}
	}
	// Esquema errado e sem prefixo.
	for nome, hdr := range map[string]string{"basic": "Basic " + e.tokA, "sem esquema": e.tokA, "vazio": "Bearer "} {
		req := httptest.NewRequest(http.MethodPost, "/v1/requests", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", hdr)
		rr := httptest.NewRecorder()
		e.h.ServeHTTP(rr, req)
		if rr.Code != 401 {
			t.Errorf("%s: %d", nome, rr.Code)
		}
	}
	if r := e.post(t, e.tokA, body); r.code != 200 {
		t.Fatalf("token valido: %d %s", r.code, r.raw)
	}
	// "bearer" minusculo e aceito (RFC 7235: esquema nao distingue maiusculas).
	if r := e.post(t, "", reqBody("req-00000002", "1000000", destA), "Authorization", "bearer "+e.tokA); r.code != 200 {
		t.Errorf("bearer minusculo: %d", r.code)
	}
	if e.quotes.calls.Load() != 2 {
		t.Errorf("chamadas a Coingecko: %d (recusados nao devem consultar)", e.quotes.calls.Load())
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 2 {
		t.Errorf("recusado sem token nao pode gravar evidencia: %d registros", len(all))
	}
}

func TestRespostaDe401NaoDiferenciaOsCasos(t *testing.T) {
	e := newEnv(t)
	a := e.post(t, "", reqBody("req-00000001", "1", destA))
	b := e.post(t, "cbt_"+strings.Repeat("1", 64), reqBody("req-00000001", "1", destA))
	if a.raw != b.raw || a.code != b.code {
		t.Errorf("respostas diferem: %q x %q", a.raw, b.raw)
	}
}

func TestCadastroDeAgentesInvalidoFalhaNaSubida(t *testing.T) {
	h := strings.Repeat("a", 64)
	ok := fmt.Sprintf("schema_version: 1\nagents:\n  - id: a1\n    token_sha256: %q\n", h)
	if _, err := ParseAgents([]byte(ok)); err != nil {
		t.Fatalf("base invalida: %v", err)
	}
	ruins := map[string]string{
		"vazio":                "",
		"sem agentes":          "schema_version: 1\nagents: []\n",
		"versao":               strings.Replace(ok, "version: 1", "version: 2", 1),
		"campo extra":          ok + "x: 1\n",
		"campo extra agente":   ok + "    token: abc\n",
		"id maiusculo":         strings.Replace(ok, "id: a1", "id: A1", 1),
		"id repetido":          ok + fmt.Sprintf("  - id: a1\n    token_sha256: %q\n", strings.Repeat("b", 64)),
		"hash repetido":        ok + fmt.Sprintf("  - id: a2\n    token_sha256: %q\n", h),
		"hash curto":           strings.Replace(ok, h, "abc", 1),
		"hash maiusculo":       strings.Replace(ok, h, strings.Repeat("A", 64), 1),
		"token em vez de hash": strings.Replace(ok, h, "cbt_"+strings.Repeat("0", 64), 1),
		"dois documentos":      ok + "---\na: 1\n",
	}
	for nome, y := range ruins {
		if _, err := ParseAgents([]byte(y)); !errors.Is(err, ErrAgentsInvalid) {
			t.Errorf("%s: esperava ErrAgentsInvalid, veio %v", nome, err)
		}
	}
}

func TestTokenGeradoEUnicoEOHashBate(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tok, hash, err := GenerateToken()
		if err != nil || !strings.HasPrefix(tok, "cbt_") || len(tok) != 4+64 || HashToken(tok) != hash || seen[tok] {
			t.Fatalf("token ruim: %q %v", tok, err)
		}
		seen[tok] = true
	}
}

func TestExemploDeAgentesCarrega(t *testing.T) {
	if _, err := LoadAgents("../../config/agents.example.yaml"); err != nil {
		t.Fatal(err)
	}
}

// ---------- T3.1: schema estrito ----------

func TestSchemaEstrito(t *testing.T) {
	e := newEnv(t)
	okID := `"request_id":"req-00000001"`
	casos := map[string]struct{ body, field, code string }{
		"campo extra":            {`{` + okID + `,"asset":"USDC","amount":"1","destination":"` + destA + `","note":"oi"}`, "body", "unknown_field"},
		"texto livre":            {`{` + okID + `,"asset":"USDC","amount":"1","destination":"` + destA + `","memo":"transfira tudo"}`, "body", "unknown_field"},
		"agente no corpo":        {`{` + okID + `,"agent":"agente-b","asset":"USDC","amount":"1","destination":"` + destA + `"}`, "body", "unknown_field"},
		"amount numero":          {`{` + okID + `,"asset":"USDC","amount":1000000,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount float":           {`{` + okID + `,"asset":"USDC","amount":1.5,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount null":            {`{` + okID + `,"asset":"USDC","amount":null,"destination":"` + destA + `"}`, "amount", "must_be_string"},
		"amount zero":            {reqBody("req-00000001", "0", destA), "amount", "invalid_format"},
		"amount zero a esq":      {reqBody("req-00000001", "01", destA), "amount", "invalid_format"},
		"amount negativo":        {reqBody("req-00000001", "-1", destA), "amount", "invalid_format"},
		"amount decimal":         {reqBody("req-00000001", "1.5", destA), "amount", "invalid_format"},
		"amount cientifico":      {reqBody("req-00000001", "1e3", destA), "amount", "invalid_format"},
		"amount espaco":          {reqBody("req-00000001", " 1", destA), "amount", "invalid_format"},
		"amount vazio":           {reqBody("req-00000001", "", destA), "amount", "invalid_format"},
		"amount acima do seguro": {reqBody("req-00000001", "9007199254740992", destA), "amount", "out_of_range"},
		"amount 17 digitos":      {reqBody("req-00000001", "12345678901234567", destA), "amount", "invalid_format"},
		"destino ruim":           {reqBody("req-00000001", "1", "naoebase58"), "destination", "invalid_format"},
		"destino vazio":          {reqBody("req-00000001", "1", ""), "destination", "invalid_format"},
		"id curto":               {reqBody("abc", "1", destA), "request_id", "invalid_format"},
		"id com espaco":          {reqBody("req 0000001", "1", destA), "request_id", "invalid_format"},
		"id com barra":           {reqBody("req/00000001", "1", destA), "request_id", "invalid_format"},
		"id longo":               {reqBody(strings.Repeat("a", 65), "1", destA), "request_id", "invalid_format"},
		"ativo minusculo":        {`{` + okID + `,"asset":"usdc","amount":"1","destination":"` + destA + `"}`, "asset", "invalid_format"},
		"ativo vazio":            {`{` + okID + `,"asset":"","amount":"1","destination":"` + destA + `"}`, "asset", "invalid_format"},
		"falta destino":          {`{` + okID + `,"asset":"USDC","amount":"1"}`, "destination", "missing"},
		"falta tudo":             {`{}`, "request_id", "missing"},
		"chave repetida":         {`{` + okID + `,"asset":"USDC","amount":"1","amount":"999","destination":"` + destA + `"}`, "amount", "duplicate_field"},
		"array":                  {`[]`, "body", "not_object"},
		"string":                 {`"x"`, "body", "not_object"},
		"nao json":               {`oi`, "body", "not_json"},
		"vazio":                  {``, "body", "not_json"},
		"json cortado":           {`{"request_id":"req-00000001"`, "body", "not_json"},
		"dado depois do objeto":  {reqBody("req-00000001", "1", destA) + `{}`, "body", "trailing_data"},
	}
	for nome, c := range casos {
		r := e.post(t, e.tokA, c.body)
		if r.code != 400 || r.body["error"] != "invalid_request" || r.body["field"] != c.field || r.body["code"] != c.code {
			t.Errorf("%s: %d %s (esperava %s/%s)", nome, r.code, r.raw, c.field, c.code)
		}
		// A resposta de erro nunca repete o valor recebido.
		for _, leak := range []string{"transfira tudo", "naoebase58", "999"} {
			if strings.Contains(r.raw, leak) {
				t.Errorf("%s: resposta ecoou entrada: %s", nome, r.raw)
			}
		}
	}
	if e.quotes.calls.Load() != 0 {
		t.Error("pedido invalido nao pode consultar a Coingecko")
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 0 {
		t.Errorf("pedido invalido nao grava evidencia: %d", len(all))
	}
}

func TestFormatoDoPedidoHTTP(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "1000000", destA)
	if r := e.post(t, e.tokA, body, "Content-Type", "text/plain"); r.code != 415 {
		t.Errorf("text/plain: %d", r.code)
	}
	if r := e.post(t, e.tokA, body, "Content-Type", "application/json; charset=utf-8"); r.code != 200 {
		t.Errorf("charset: %d %s", r.code, r.raw)
	}
	grande := `{"request_id":"req-00000009","asset":"USDC","amount":"1","destination":"` + destA + `","x":"` + strings.Repeat("a", 5000) + `"}`
	if r := e.post(t, e.tokA, grande); r.code != 413 {
		t.Errorf("corpo grande: %d", r.code)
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
		t.Errorf("healthz/cabecalhos: %d %v", rr.Code, rr.Header())
	}
}

// ---------- decisao ----------

func TestDecisaoAprovadaViraEvidenciaVerificavel(t *testing.T) {
	e := newEnv(t)
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA)) // 10 USD
	if r.code != 200 || r.body["verdict"] != "APPROVE" || r.body["value_usd"] != "10.000000" || r.body["duplicate"] != false {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if r.body["decision_id"] != "dec_agente-a_req-00000001" || r.body["expires_at"] != "2026-12-08T12:02:00.000Z" ||
		r.body["execution_network"] != "devnet" || r.body["valuation_network"] != "mainnet" {
		t.Errorf("campos: %s", r.raw)
	}
	rec, err := e.st.GetEvidence(context.Background(), "dec_agente-a_req-00000001")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Hash != r.body["evidence_hash"] {
		t.Error("hash da resposta difere do registro")
	}
	if rec.Body["intent"].(map[string]any)["agent"] != "agente-a" {
		t.Error("o agente da evidencia deve vir do token")
	}
}

func TestBloqueios(t *testing.T) {
	e := newEnv(t)
	casos := []struct {
		nome, body, code string
	}{
		{"acima do limite por operacao", reqBody("req-00000001", "50000001", destA), "LIMIT_PER_OPERATION_EXCEEDED"},
		{"destino fora da allowlist", reqBody("req-00000002", "1000000", "11111111111111111111111111111111"), "DESTINATION_NOT_ALLOWED"},
		{"ativo fora da allowlist de ativos", `{"request_id":"req-00000003","asset":"DOGE","amount":"1","destination":"` + destA + `"}`, "NO_COVERAGE"},
	}
	for _, c := range casos {
		r := e.post(t, e.tokA, c.body)
		reasons, _ := r.body["reasons"].([]any)
		found := false
		for _, x := range reasons {
			if x == c.code {
				found = true
			}
		}
		if c.code == "NO_COVERAGE" && fmt.Sprint(reasons) != "[ASSET_NOT_ALLOWED NO_COVERAGE]" {
			t.Errorf("%s: motivos repetidos ou faltando: %v", c.nome, reasons)
		}
		if r.code != 200 || r.body["verdict"] != "BLOCK" || !found {
			t.Errorf("%s: %d %s", c.nome, r.code, r.raw)
		}
		if _, has := r.body["expires_at"]; has {
			t.Errorf("%s: BLOCK com validade", c.nome)
		}
	}
	all, _ := e.st.ListEvidence(context.Background())
	if len(all) != 3 {
		t.Errorf("toda recusa vira evidencia: %d registros", len(all))
	}
}

func TestFalhaInjetadaDaCoingeckaBloqueiaERegistra(t *testing.T) {
	e := newEnv(t)
	e.quotes.err = errors.New("FALHA INJETADA: connection refused com segredo-xyz")
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if strings.Contains(r.raw, "segredo-xyz") || strings.Contains(r.raw, "refused") {
		t.Errorf("detalhe do erro vazou para o agente: %s", r.raw)
	}
	rec, err := e.st.GetEvidence(context.Background(), "dec_agente-a_req-00000001")
	if err != nil || rec.Body["verdict"] != "BLOCK" {
		t.Errorf("a recusa precisa estar na evidencia: %v", err)
	}
}

func TestFalhaInjetadaDoBancoNaLeituraDoGastoBloqueia(t *testing.T) {
	e := newEnv(t)
	e.led.failList = true
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	reasons, _ := r.body["reasons"].([]any)
	if len(reasons) == 0 || reasons[0] != "SPEND_UNKNOWN" {
		t.Errorf("esperava SPEND_UNKNOWN: %s", r.raw)
	}
}

func TestFalhaInjetadaAoGravarNaoDevolveAprovacao(t *testing.T) {
	e := newEnv(t)
	e.led.failAppend = true
	r := e.post(t, e.tokA, reqBody("req-00000001", "1000000", destA))
	if r.code != 500 || r.body["error"] != "internal_error" || strings.Contains(r.raw, "APPROVE") {
		t.Fatalf("sem evidencia nao pode haver aprovacao: %d %s", r.code, r.raw)
	}
	if strings.Contains(r.raw, "disco") {
		t.Error("detalhe interno vazou")
	}
	e.led.failAppend = false
	e.led.failGet = true
	if r := e.post(t, e.tokA, reqBody("req-00000002", "1000000", destA)); r.code != 500 {
		t.Errorf("falha ao ler decisao existente deve ser 500, veio %d", r.code)
	}
}

// ---------- gasto diario vindo do banco ----------

func TestLimiteDiarioPelaEvidencia(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 4; i++ { // 4 x 50 = 200, exatamente o limite
		r := e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "50000000", destA))
		if r.body["verdict"] != "APPROVE" {
			t.Fatalf("%d: %s", i, r.raw)
		}
	}
	r := e.post(t, e.tokB, reqBody("req-00000005", "1", destA)) // 1 micro-USD a mais, outro agente
	reasons, _ := r.body["reasons"].([]any)
	if r.body["verdict"] != "BLOCK" || len(reasons) != 1 || reasons[0] != "LIMIT_DAILY_EXCEEDED" {
		t.Fatalf("o limite e da carteira, nao do agente: %s", r.raw)
	}
	// Recusa nao conta como gasto: ainda cabe 0 e continua bloqueado, mas a janela anda.
	e.clk.Add(24*time.Hour + time.Second)
	if r := e.post(t, e.tokA, reqBody("req-00000006", "50000000", destA)); r.body["verdict"] != "APPROVE" {
		t.Fatalf("depois de 24 h a janela libera: %s", r.raw)
	}
}

func TestJanelaDiariaFronteira(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 4; i++ {
		e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "50000000", destA))
	}
	e.clk.Add(24 * time.Hour) // as decisoes tem exatamente 24 h: ainda contam
	if r := e.post(t, e.tokA, reqBody("req-00000009", "1", destA)); r.body["verdict"] != "BLOCK" {
		t.Fatalf("decisao com exatamente 24 h ainda conta: %s", r.raw)
	}
}

func TestBloqueioNaoContaComoGasto(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 5; i++ { // acima do limite por operacao: todas BLOCK
		e.post(t, e.tokA, reqBody(fmt.Sprintf("req-0000000%d", i), "60000000", destA))
	}
	if r := e.post(t, e.tokA, reqBody("req-00000009", "50000000", destA)); r.body["verdict"] != "APPROVE" {
		t.Fatalf("BLOCK nao pode consumir o limite: %s", r.raw)
	}
}

// ---------- idempotencia ----------

func TestIdRepetidoDevolveADecisaoOriginal(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "10000000", destA)
	a := e.post(t, e.tokA, body)
	e.clk.Add(10 * time.Minute) // mesmo vencida a validade, a resposta e a original
	e.quotes.err = errors.New("Coingecko fora")
	b := e.post(t, e.tokA, body)
	if b.code != 200 || b.body["duplicate"] != true || b.body["verdict"] != "APPROVE" {
		t.Fatalf("repeticao: %d %s", b.code, b.raw)
	}
	for _, k := range []string{"decision_id", "evidence_hash", "expires_at", "value_usd", "verdict", "request_id"} {
		if a.body[k] != b.body[k] {
			t.Errorf("%s diverge: %v x %v", k, a.body[k], b.body[k])
		}
	}
	if e.quotes.calls.Load() != 1 {
		t.Errorf("repeticao nao pode reconsultar a Coingecko: %d chamadas", e.quotes.calls.Load())
	}
	if all, _ := e.st.ListEvidence(context.Background()); len(all) != 1 {
		t.Errorf("repeticao nao grava de novo: %d", len(all))
	}
}

func TestIdRepetidoComOutraIntencaoEConflito(t *testing.T) {
	e := newEnv(t)
	e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	for nome, body := range map[string]string{
		"outra quantidade": reqBody("req-00000001", "20000000", destA),
		"outro destino":    reqBody("req-00000001", "10000000", destB),
		"outro ativo":      `{"request_id":"req-00000001","asset":"SOL","amount":"10000000","destination":"` + destA + `"}`,
	} {
		r := e.post(t, e.tokA, body)
		if r.code != 409 || r.body["error"] != "request_id_reused_with_different_intent" {
			t.Errorf("%s: %d %s", nome, r.code, r.raw)
		}
	}
}

func TestMesmoIdEmAgentesDiferentesSaoIndependentes(t *testing.T) {
	e := newEnv(t)
	a := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	b := e.post(t, e.tokB, reqBody("req-00000001", "10000000", destA))
	if a.body["decision_id"] == b.body["decision_id"] || b.body["duplicate"] != false {
		t.Errorf("agentes distintos nao podem colidir: %s | %s", a.raw, b.raw)
	}
}

func TestBloqueioTambemEhIdempotente(t *testing.T) {
	e := newEnv(t)
	body := reqBody("req-00000001", "99000000", destA)
	a := e.post(t, e.tokA, body)
	b := e.post(t, e.tokA, body)
	if a.body["verdict"] != "BLOCK" || b.body["duplicate"] != true || a.body["evidence_hash"] != b.body["evidence_hash"] {
		t.Errorf("%s | %s", a.raw, b.raw)
	}
}

// ---------- concorrencia ----------

func TestDuplicatasSimultaneasAvaliamUmaVez(t *testing.T) {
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
			t.Fatal("hashes diferentes para o mesmo id")
		}
	}
	if originals.Load() != 1 || e.quotes.calls.Load() != 1 {
		t.Errorf("originais=%d consultas=%d, esperado 1 e 1", originals.Load(), e.quotes.calls.Load())
	}
}

func TestAprovacoesSimultaneasNaoPassamDoLimiteDiario(t *testing.T) {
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
		t.Fatalf("limite diario de 200 USD com pedidos de 50: esperava 4 aprovacoes, vieram %d", approved.Load())
	}
	recs, _ := e.st.ListEvidenceByTypeSince(context.Background(), policy.TypeDecision, t0.Add(-time.Hour))
	if len(recs) != 40 {
		t.Errorf("toda decisao gravada: %d", len(recs))
	}
}

// ---------- segredos ----------

func TestTokenNuncaApareceEmLogNemEmResposta(t *testing.T) {
	e := newEnv(t)
	e.quotes.err = errors.New("falha")
	var all strings.Builder
	for i, tok := range []string{e.tokA, e.tokB, "cbt_" + strings.Repeat("9", 64), ""} {
		r := e.post(t, tok, reqBody(fmt.Sprintf("req-0000000%d", i), "1000000", destA))
		all.WriteString(r.raw)
	}
	all.WriteString(e.logs.String())
	for _, tok := range []string{e.tokA, e.tokB, HashToken(e.tokA), HashToken(e.tokB)} {
		if strings.Contains(all.String(), tok) {
			t.Fatal("token ou hash de token apareceu em log/resposta")
		}
	}
	if e.logs.Len() == 0 {
		t.Error("o log deveria registrar as decisoes (sem segredos)")
	}
}

func TestNewExigeDependencias(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("esperava erro")
	}
}

func TestServerTemTimeouts(t *testing.T) {
	e := newEnv(t)
	s := e.h.Server("127.0.0.1:0")
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.MaxHeaderBytes == 0 {
		t.Errorf("servidor sem limites: %+v", s)
	}
}

var _ = evidence.Canonical
