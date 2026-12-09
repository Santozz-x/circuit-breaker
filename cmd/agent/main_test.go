package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"circuitbreaker/internal/analyst/gemini"
)

const (
	fakeKey   = "fake-model-key-for-tests"
	fakeToken = "fake-agent-token-for-tests"
)

func TestRunCommand(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{\"action\":\"pay\",\"asset\":\"SOL\",\"amount\":\"0.002\",\"destination\":\"ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw\"}"}]}}]}`))
	}))
	defer model.Close()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"decision_id":"dec_x","verdict":"APPROVE","reasons":[]}`))
	}))
	defer gw.Close()
	env := map[string]string{"CB_AGENT_TOKEN": fakeToken, "CB_GATEWAY_URL": gw.URL, "GEMINI_API_KEY": fakeKey}
	getenv := func(k string) string { return env[k] }
	log := filepath.Join(t.TempDir(), "sub", "agent.jsonl")
	args := []string{"-inbox", "../../config/agent.inbox.example.json", "-cycles", "1", "-log", log}
	var out, errw bytes.Buffer
	if err := run(context.Background(), args, getenv, &out, &errw, gemini.WithBaseURL(model.URL)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "approved=1") || !strings.Contains(out.String(), "SIMULATED") {
		t.Errorf("output: %s", out.String())
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{out.String(), errw.String(), string(data)} {
		if strings.Contains(s, fakeKey) || strings.Contains(s, fakeToken) {
			t.Errorf("secret printed: %s", s)
		}
	}
	if fi, _ := os.Stat(log); fi.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v", fi.Mode().Perm())
	}
	for _, bad := range [][]string{{"-cycles", "0"}, {"-cycles", "10001"}, {"-interval", "10ms"}, {"extra"}} {
		if err := run(context.Background(), append(append([]string{}, args...), bad...), getenv, &out, &errw); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	for _, k := range []string{"CB_AGENT_TOKEN", "GEMINI_API_KEY"} {
		old := env[k]
		env[k] = ""
		if err := run(context.Background(), args, getenv, &out, &errw); err == nil {
			t.Errorf("ran without %s", k)
		}
		env[k] = old
	}
}
