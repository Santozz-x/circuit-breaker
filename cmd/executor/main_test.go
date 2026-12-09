package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"circuitbreaker/internal/executor"
)

const pub = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"

func fullEnv() map[string]string {
	return map[string]string{
		"SOLANA_RPC_URL":        "https://rpc.example.invalid/SECRET-PATH", // secrets-scan:allow
		"EXECUTOR_KEYPAIR_PATH": "/nonexistent/executor.json", "CB_ANCHOR_PUBKEY": pub,
		"EXECUTOR_MAX_LAMPORTS": "1000", "EXECUTOR_DAILY_LAMPORTS": "2000", "EXECUTOR_DESTINATIONS": pub,
	}
}

func get(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigRequiresEveryLimit(t *testing.T) {
	c, err := executor.LoadConfig(get(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.String(), "SECRET-PATH") {
		t.Error("the RPC URL leaked")
	}
	for k := range fullEnv() {
		m := fullEnv()
		delete(m, k)
		if _, err := executor.LoadConfig(get(m)); !errors.Is(err, executor.ErrConfig) {
			t.Errorf("without %s: %v", k, err)
		}
	}
	for k, v := range map[string]string{
		"EXECUTOR_MAX_LAMPORTS": "0", "EXECUTOR_DAILY_LAMPORTS": "-1",
		"EXECUTOR_DESTINATIONS": pub + ",nope", "CB_ANCHOR_PUBKEY": "x",
	} {
		m := fullEnv()
		m[k] = v
		if _, err := executor.LoadConfig(get(m)); !errors.Is(err, executor.ErrConfig) {
			t.Errorf("%s=%s: %v", k, v, err)
		}
	}
}

func TestUsageAndMissingKeyNeverStart(t *testing.T) {
	for _, args := range [][]string{nil, {"run"}, {"run", "a", "b"}, {"send"}, {"watch", "x"}} {
		var out, errw bytes.Buffer
		if c := run(context.Background(), args, get(fullEnv()), &out, &errw); c != exitConfig {
			t.Errorf("%v: %d", args, c)
		}
	}
	var out, errw bytes.Buffer
	if c := run(context.Background(), []string{"reconcile"}, get(fullEnv()), &out, &errw); c != exitConfig {
		t.Errorf("missing keypair: %d %s", c, errw.String())
	}
	if strings.Contains(out.String()+errw.String(), "SECRET-PATH") {
		t.Error("the RPC URL leaked")
	}
}

// T5.3: the gateway process contains no code that reads the executor key. The
// package that does is not even linked into it.
func TestGatewayDoesNotContainTheExecutor(t *testing.T) {
	deps, err := exec.Command("go", "list", "-deps", "../gateway").Output()
	if err != nil {
		t.Skip("go list unavailable")
	}
	if strings.Contains(string(deps), "circuitbreaker/internal/executor") {
		t.Error("the gateway links the executor")
	}
	src, err := exec.Command("grep", "-rl", "EXECUTOR_KEYPAIR", "../gateway", "../../internal/app", "../../internal/gateway").Output()
	if err == nil && len(src) > 0 {
		t.Errorf("gateway code mentions the executor key: %s", src)
	}
}
