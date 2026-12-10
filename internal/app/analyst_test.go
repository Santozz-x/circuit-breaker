package app

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"circuitbreaker/internal/analyst"
)

const geminiFake = "AQ.TEST-gemini-not-a-real-key-0123456789" // secrets-scan:allow

type stubModel struct {
	out   string
	err   error
	calls atomic.Int64
}

func (*stubModel) Name() string { return "stub-model" }
func (s *stubModel) Complete(context.Context, string, string) (string, error) {
	s.calls.Add(1)
	return s.out, s.err
}

// swapModel replaces the provider for one test and records what Build asked for.
func swapModel(t *testing.T, m analyst.Model, err error) (gotKey, gotModel *string) {
	t.Helper()
	old := newModel
	k, mo := new(string), new(string)
	newModel = func(key Secret, model string) (analyst.Model, error) {
		*k, *mo = string(key), model
		return m, err
	}
	t.Cleanup(func() { newModel = old })
	return k, mo
}

func analystFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	doc := fmt.Sprintf(policyYAML, 1, "50") + "analyst:\n  required: true\n"
	if err := os.WriteFile(f.cfg.PolicyPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cfg.GeminiKey = Secret(geminiFake)
	return f
}

func TestLoadConfigReadsTheAnalystSettingsAndHidesTheKey(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"COINGECKO_API_KEY": fakeKey, "GEMINI_API_KEY": " " + geminiFake + "\n", "GEMINI_MODEL": "gemini-3.5-flash"}))
	if err != nil || string(c.GeminiKey) != geminiFake || c.GeminiModel != "gemini-3.5-flash" {
		t.Fatalf("%+v %v", c, err)
	}
	if s := fmt.Sprintf("%v %+v %#v", c, c, c); strings.Contains(s, geminiFake) {
		t.Errorf("the Gemini key leaked: %s", s)
	}
	// Optional: a policy without the analyst needs neither.
	if c, err := LoadConfig(env(map[string]string{"COINGECKO_API_KEY": fakeKey})); err != nil || c.GeminiKey != "" {
		t.Errorf("%+v %v", c, err)
	}
}

func TestAnalystPolicyDecidesEndToEnd(t *testing.T) {
	m := &stubModel{out: `{"verdict":"NO_OBJECTION","findings":[],"summary":"nothing"}`}
	key, model := swapModel(t, m, nil)
	f := analystFixture(t)
	f.cfg.GeminiModel = "gemini-3.5-flash-lite"
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if *key != geminiFake || *model != "gemini-3.5-flash-lite" {
		t.Errorf("the provider was built with the wrong settings: %q", *model)
	}
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()

	code, ok := post(t, srv.URL, f.token, solBody("req-00000001", "500000000"))
	if code != 200 || ok["verdict"] != "APPROVE" || m.calls.Load() != 1 {
		t.Fatalf("%d %v calls=%d", code, ok, m.calls.Load())
	}
	rec, err := a.Store.GetEvidence(context.Background(), "dec_agent-a_req-00000001")
	if err != nil {
		t.Fatal(err)
	}
	if an, _ := rec.Body["analyst"].(map[string]any); an["status"] != "OK" || an["model"] != "stub-model" {
		t.Errorf("analyst evidence: %v", an)
	}
	// Over the limit: refused before the model is asked.
	if _, big := post(t, srv.URL, f.token, solBody("req-00000002", "1000000000")); big["verdict"] != "BLOCK" || m.calls.Load() != 1 {
		t.Errorf("%v calls=%d", big, m.calls.Load())
	}
}

// INJECTED FAILURE: the provider is down at decision time.
func TestAnalystProviderDownBlocksInTheFullStartup(t *testing.T) {
	swapModel(t, &stubModel{err: errors.New("503")}, nil)
	f := analystFixture(t)
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()
	if code, r := post(t, srv.URL, f.token, solBody("req-00000001", "500000000")); code != 200 || r["verdict"] != "BLOCK" {
		t.Fatalf("%d %v", code, r)
	}
}

func TestAnalystStartupRefusedWithoutAUsableModel(t *testing.T) {
	cases := map[string]func(f *fixture){
		"key missing": func(f *fixture) { f.cfg.GeminiKey = "" },
	}
	for name, mut := range cases {
		swapModel(t, &stubModel{}, nil)
		f := analystFixture(t)
		mut(f)
		if a, err := Build(context.Background(), f.cfg, quiet(), nil); err == nil || !errors.Is(err, ErrConfig) {
			if a != nil {
				a.Store.Close()
			}
			t.Errorf("%s: %v", name, err)
		}
	}
	// The provider refuses the settings (e.g. a bad model name): refused, and the error has no key.
	swapModel(t, nil, errors.New("gemini: invalid model name"))
	f := analystFixture(t)
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err == nil || !errors.Is(err, ErrConfig) || strings.Contains(err.Error(), geminiFake) {
		if a != nil {
			a.Store.Close()
		}
		t.Errorf("%v", err)
	}
}

func TestPolicyWithoutAnalystNeverBuildsAProvider(t *testing.T) {
	old := newModel
	newModel = func(Secret, string) (analyst.Model, error) {
		t.Error("the provider must not be built when the policy does not require the analyst")
		return nil, errors.New("no")
	}
	defer func() { newModel = old }()
	f := newFixture(t)
	f.cfg.GeminiKey = Secret(geminiFake) // present but unused
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Store.Close()
}

// The real constructor, with the real package: a bad model name is refused at startup.
func TestRealProviderRejectsABadModelAtStartup(t *testing.T) {
	f := analystFixture(t)
	f.cfg.GeminiModel = "../etc/passwd"
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err == nil || strings.Contains(err.Error(), geminiFake) {
		if a != nil {
			a.Store.Close()
		}
		t.Fatalf("%v", err)
	}
	f.cfg.GeminiModel = ""
	a, err = Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatalf("default model should start: %v", err)
	}
	a.Store.Close()
}
