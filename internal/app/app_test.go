package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/policy"
)

const (
	fakeKey = "CG-TESTE-nao-e-chave-real-app"
	destA   = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	wSOL    = "So11111111111111111111111111111111111111112"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadConfigPadroes(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"COINGECKO_API_KEY": fakeKey}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != DefaultListen || c.DBPath != DefaultDB || c.PolicyPath != "config/policy.yaml" || c.AllowRemote {
		t.Errorf("%+v", c)
	}
}

func TestLoadConfigRecusa(t *testing.T) {
	base := map[string]string{"COINGECKO_API_KEY": fakeKey}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range base {
			m[a] = b
		}
		m[k] = v
		return m
	}
	ruins := map[string]map[string]string{
		"sem chave":         {},
		"chave so espacos":  {"COINGECKO_API_KEY": "   "},
		"remote invalido":   with("CB_ALLOW_REMOTE", "yes"),
		"listen sem porta":  with("CB_LISTEN", "127.0.0.1"),
		"listen todas":      with("CB_LISTEN", "0.0.0.0:8080"),
		"listen vazio host": with("CB_LISTEN", ":8080"),
		"listen ip publico": with("CB_LISTEN", "203.0.113.5:8080"),
		"listen ipv6 todas": with("CB_LISTEN", "[::]:8080"),
		"listen nome":       with("CB_LISTEN", "gateway.example.com:8080"),
	}
	for nome, m := range ruins {
		if _, err := LoadConfig(env(m)); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: esperava ErrConfig, veio %v", nome, err)
		}
	}
	for _, ok := range []string{"127.0.0.1:0", "localhost:8080", "[::1]:8080", "127.0.0.2:9"} {
		if _, err := LoadConfig(env(with("CB_LISTEN", ok))); err != nil {
			t.Errorf("%s deveria passar: %v", ok, err)
		}
	}
	// Exposicao so com autorizacao explicita.
	m := with("CB_LISTEN", "0.0.0.0:8080")
	m["CB_ALLOW_REMOTE"] = "1"
	if c, err := LoadConfig(env(m)); err != nil || !c.AllowRemote {
		t.Errorf("CB_ALLOW_REMOTE=1: %v", err)
	}
}

func TestMensagemDeErroDeListenNaoTemAChave(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{"COINGECKO_API_KEY": fakeKey, "CB_LISTEN": "0.0.0.0:1"}))
	if err == nil || strings.Contains(err.Error(), fakeKey) {
		t.Fatalf("%v", err)
	}
}

func TestSecretNuncaSeImprime(t *testing.T) {
	c := Config{APIKey: Secret(fakeKey), Listen: "x"}
	j, _ := json.Marshal(c)
	var logs strings.Builder
	log.New(&logs, "", 0).Printf("%v %+v %#v %s %q", c, c, c, c.APIKey, c.APIKey)
	for _, s := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprint(c.APIKey), string(j), logs.String()} {
		if strings.Contains(s, fakeKey) {
			t.Fatalf("chave vazou: %s", s)
		}
		if !strings.Contains(s, "[redacted]") && !strings.Contains(s, "Listen") {
			t.Errorf("esperava marca de redacao: %s", s)
		}
	}
	if string(c.APIKey) != fakeKey {
		t.Error("o valor real tem que continuar acessivel pela conversao explicita")
	}
}

// ---------- Build ----------

type fixture struct {
	dir      string
	cfg      Config
	token    string
	cgCalls  *int
	cgStatus *int
	cg       *httptest.Server
}

const policyYAML = `schema_version: 1
name: demo
version: %d
limits:
  per_operation_usd: "%s"
  daily_usd: "200"
assets:
  - SOL
destinations:
  - ` + destA + `
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

func writePolicy(t *testing.T, f *fixture, version int, perOp string) {
	t.Helper()
	if err := os.WriteFile(f.cfg.PolicyPath, []byte(fmt.Sprintf(policyYAML, version, perOp)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	calls, status := 0, 200
	cg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("x-cg-pro-api-key") != fakeKey {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{%q:{"usd":60,"last_updated_at":%d}}`, wSOL, time.Now().Unix()-5)
	}))
	t.Cleanup(cg.Close)

	tok, hash, _ := gateway.GenerateToken()
	f := &fixture{dir: dir, token: tok, cgCalls: &calls, cgStatus: &status, cg: cg}
	f.cfg = Config{
		Listen: "127.0.0.1:0", DBPath: filepath.Join(dir, "data", "cb.db"),
		PolicyPath: filepath.Join(dir, "policy.yaml"), AssetsPath: filepath.Join(dir, "assets.json"),
		AgentsPath: filepath.Join(dir, "agents.yaml"), BaseURL: cg.URL, APIKey: Secret(fakeKey),
	}
	writePolicy(t, f, 1, "50")
	assets, _ := os.ReadFile("../../config/assets.example.json")
	os.WriteFile(f.cfg.AssetsPath, assets, 0o600)
	os.WriteFile(f.cfg.AgentsPath, []byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agente-a\n    token_sha256: %q\n", hash)), 0o600)
	return f
}

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

func post(t *testing.T, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/requests", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func solBody(id, lamports string) string {
	return fmt.Sprintf(`{"request_id":%q,"asset":"SOL","amount":%q,"destination":%q}`, id, lamports, destA)
}

func TestSubidaCompletaDecideDePontaAPonta(t *testing.T) {
	f := newFixture(t)
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()

	code, ok := post(t, srv.URL, f.token, solBody("req-00000001", "500000000")) // 0,5 SOL a 60 = 30 USD
	if code != 200 || ok["verdict"] != "APPROVE" || ok["value_usd"] != "30.000000" {
		t.Fatalf("%d %v", code, ok)
	}
	code, big := post(t, srv.URL, f.token, solBody("req-00000002", "1000000000")) // 60 USD > 50
	if code != 200 || big["verdict"] != "BLOCK" {
		t.Fatalf("%d %v", code, big)
	}
	if code, _ := post(t, srv.URL, "cbt_"+strings.Repeat("0", 64), solBody("req-00000003", "1")); code != 401 {
		t.Errorf("token errado: %d", code)
	}
	// O preco veio do (falso) servidor Coingecko, com a chave no header, e ficou guardado.
	rec, err := a.Store.GetEvidence(context.Background(), "dec_agente-a_req-00000001")
	if err != nil {
		t.Fatal(err)
	}
	callID := rec.Body["valuation"].(map[string]any)["quote_call_id"].(string)
	if _, err := a.Store.GetCall(context.Background(), callID); err != nil {
		t.Errorf("chamada bruta nao guardada: %v", err)
	}
}

func TestFalhaInjetadaDaCoingeckaNaSubidaCompletaBloqueia(t *testing.T) {
	f := newFixture(t)
	*f.cgStatus = 503
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()
	code, r := post(t, srv.URL, f.token, solBody("req-00000001", "1000"))
	if code != 200 || r["verdict"] != "BLOCK" {
		t.Fatalf("FALHA INJETADA (503) deve bloquear: %d %v", code, r)
	}
}

func TestPoliticaERegistradaUmaVezEMudancaFicaNoHistorico(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	a1, err := Build(ctx, f.cfg, quiet(), nil)
	if err != nil || !a1.PolicyChanged {
		t.Fatalf("primeira subida: %v changed=%v", err, a1 != nil && a1.PolicyChanged)
	}
	h1 := a1.Policy.Hash()
	a1.Store.Close()

	a2, err := Build(ctx, f.cfg, quiet(), nil)
	if err != nil || a2.PolicyChanged {
		t.Fatalf("reiniciar com a mesma politica nao grava de novo: %v changed=%v", err, a2 != nil && a2.PolicyChanged)
	}
	a2.Store.Close()

	writePolicy(t, f, 2, "40") // mudou valor e versao
	a3, err := Build(ctx, f.cfg, quiet(), nil)
	if err != nil || !a3.PolicyChanged {
		t.Fatalf("mudanca de politica: %v", err)
	}
	defer a3.Store.Close()
	last, err := a3.Store.LastEvidenceOfType(ctx, policy.TypePolicyChange)
	if err != nil {
		t.Fatal(err)
	}
	if last.Body["previous_policy_hash"] != h1 || last.Body["policy"].(map[string]any)["hash"] != a3.Policy.Hash() || h1 == a3.Policy.Hash() {
		t.Errorf("historico de mudanca: %+v", last.Body)
	}
	all, _ := a3.Store.ListEvidence(ctx)
	if len(all) != 2 {
		t.Errorf("esperava 2 policy_change, vieram %d", len(all))
	}
}

func TestSubidaRecusada(t *testing.T) {
	cases := map[string]func(f *fixture){
		"politica ausente":          func(f *fixture) { os.Remove(f.cfg.PolicyPath) },
		"politica invalida":         func(f *fixture) { os.WriteFile(f.cfg.PolicyPath, []byte("name: x\n"), 0o600) },
		"ativos ausentes":           func(f *fixture) { os.Remove(f.cfg.AssetsPath) },
		"ativos invalidos":          func(f *fixture) { os.WriteFile(f.cfg.AssetsPath, []byte("{}"), 0o600) },
		"agentes ausentes":          func(f *fixture) { os.Remove(f.cfg.AgentsPath) },
		"agentes invalidos":         func(f *fixture) { os.WriteFile(f.cfg.AgentsPath, []byte("agents: []\n"), 0o600) },
		"url base insegura":         func(f *fixture) { f.cfg.BaseURL = "https://evil.example.com/api/v3" },
		"chave vazia":               func(f *fixture) { f.cfg.APIKey = "" },
		"banco em lugar impossivel": func(f *fixture) { f.cfg.DBPath = filepath.Join(f.cfg.PolicyPath, "x", "db") },
		"ativo da politica sem entrada em assets": func(f *fixture) {
			os.WriteFile(f.cfg.PolicyPath, []byte(strings.Replace(fmt.Sprintf(policyYAML, 1, "50"), "- SOL", "- USDC", 1)), 0o600)
		},
	}
	for nome, mut := range cases {
		f := newFixture(t)
		mut(f)
		a, err := Build(context.Background(), f.cfg, quiet(), nil)
		if err == nil {
			a.Store.Close()
			t.Errorf("%s: a subida deveria ser recusada", nome)
			continue
		}
		if strings.Contains(err.Error(), fakeKey) {
			t.Errorf("%s: erro vazou a chave: %v", nome, err)
		}
	}
}

func TestPastaDoBancoFicaPrivada(t *testing.T) {
	f := newFixture(t)
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	st, err := os.Stat(filepath.Dir(f.cfg.DBPath))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Errorf("pasta do banco com permissao aberta: %v", st.Mode().Perm())
	}
	fi, err := os.Stat(f.cfg.DBPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("arquivo do banco deve ser 0600: %v %v", fi, err)
	}
}

func TestServeEncerraComGraciosidade(t *testing.T) {
	f := newFixture(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Listen = l.Addr().String()
	l.Close()
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	var resp *http.Response
	for i := 0; i < 50; i++ {
		if resp, err = http.Get("http://" + f.cfg.Listen + "/healthz"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("encerramento: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("o servidor nao encerrou")
	}
}

func TestServeFalhaSeAPortaEstaOcupada(t *testing.T) {
	f := newFixture(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	f.cfg.Listen = l.Addr().String()
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if err := a.Serve(context.Background()); err == nil {
		t.Fatal("esperava erro de porta ocupada")
	}
}

// postOnce e como post, mas devolve codigo 0 se a conexao falhar (servidor subindo).
func postOnce(t *testing.T, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/requests", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// Pasta preexistente e aberta (0755): o banco e os arquivos -wal e -shm, que
// guardam as ultimas decisoes e respostas brutas, nunca podem ficar legiveis
// por outros.
func TestArquivosDoBancoSao0600MesmoEmPastaAberta(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Dir(f.cfg.DBPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()
	if code, _ := post(t, srv.URL, f.token, solBody("req-00000001", "500000000")); code != 200 {
		t.Fatal(code)
	}
	ents, _ := os.ReadDir(dir)
	seen := 0
	for _, e := range ents {
		i, _ := e.Info()
		seen++
		if i.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s com permissao %v", e.Name(), i.Mode().Perm())
		}
	}
	if seen < 3 {
		t.Errorf("esperava banco, -wal e -shm; viu %d arquivos", seen)
	}
}
