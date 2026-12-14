// Command cbctl: operations utilities for the Circuit Breaker.
//
//	cbctl token new            generates an agent token (prints the hash for the registry)
//	cbctl anchor               anchors on devnet whatever has not been anchored yet
//	cbctl verify <id> [--offline]   checks a record end to end
//	cbctl export [--since D] [--decision ID] [--out FILE] [--force]   evidence bundle for a third party
//	cbctl breaker status            stored state of each asset
//	cbctl breaker replay <asset> <ohlcv.json>   the rules over past candles
//
// Configuration only through the environment. The RPC URL (it may carry the
// provider key) and the keypair content are never printed; the keypair path
// only appears in the permission error, for whoever needs to fix it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/app"
	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

// Exit codes of `verify`: 0 verified, 1 failed, 2 incomplete/usage.
const (
	exitOK         = 0
	exitFailed     = 1
	exitIncomplete = 2
)

// newChain exists so the tests can swap the network.
var newChain = func(rawURL string) (anchor.Chain, error) { return anchor.NewRPCChain(rawURL) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	if len(args) == 0 {
		return usage(errw)
	}
	switch {
	case args[0] == "token" && len(args) == 2 && args[1] == "new":
		return cmdToken(out, errw)
	case args[0] == "anchor" && len(args) == 1:
		return cmdAnchor(ctx, getenv, out, errw)
	case args[0] == "breaker":
		return cmdBreaker(ctx, args[1:], getenv, out, errw)
	case args[0] == "verify":
		return cmdVerify(ctx, args[1:], getenv, out, errw)
	case args[0] == "export":
		return cmdExport(ctx, args[1:], getenv, out, errw)
	}
	return usage(errw)
}

func usage(w io.Writer) int {
	fmt.Fprintln(w, "usage: cbctl token new | cbctl anchor | cbctl verify <id> [--offline] | cbctl export [--since DATE] [--decision ID] [--out FILE] [--force] | cbctl breaker status | cbctl breaker replay <asset> <ohlcv.json>")
	return exitIncomplete
}

func cmdToken(out, errw io.Writer) int {
	token, hash, err := gateway.GenerateToken()
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	// The token goes to stdout (copy it to the agent); the hash is the registry line.
	fmt.Fprintln(out, "token (hand it to the agent, do not keep it in a versioned file):")
	fmt.Fprintln(out, token)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "line for config/agents.yaml:")
	fmt.Fprintf(out, "    token_sha256: %q\n", hash)
	return exitOK
}

// openDB opens a database that already exists: cbctl never creates a database
// by mistake (a wrong path would become an empty database and a misleading "verify").
func openDB(getenv func(string) string) (*store.Store, error) {
	path := strings.TrimSpace(getenv("CB_DB"))
	if path == "" {
		path = app.DefaultDB
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("database %q does not exist or is not a file (CB_DB)", path)
	}
	return store.Open(path)
}

func pubkeyFromEnv(getenv func(string) string) (solana.PublicKey, error) {
	v := strings.TrimSpace(getenv("CB_ANCHOR_PUBKEY"))
	if v == "" {
		return solana.PublicKey{}, errors.New("CB_ANCHOR_PUBKEY missing: the public key that must sign the anchors is the trust root")
	}
	pk, err := solana.PublicKeyFromBase58(v)
	if err != nil {
		return solana.PublicKey{}, errors.New("invalid CB_ANCHOR_PUBKEY")
	}
	return pk, nil
}

func cmdAnchor(ctx context.Context, getenv func(string) string, out, errw io.Writer) int {
	rpcURL := strings.TrimSpace(getenv("SOLANA_RPC_URL"))
	keyPath := strings.TrimSpace(getenv("GATEWAY_KEYPAIR_PATH"))
	if rpcURL == "" || keyPath == "" {
		fmt.Fprintln(errw, "error: SOLANA_RPC_URL and GATEWAY_KEYPAIR_PATH are required (see .env.example)")
		return exitFailed
	}
	key, err := anchor.LoadKeypair(keyPath)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	// If the expected public key is configured, the loaded keypair must be it.
	if strings.TrimSpace(getenv("CB_ANCHOR_PUBKEY")) != "" {
		want, err := pubkeyFromEnv(getenv)
		if err != nil {
			fmt.Fprintln(errw, "error:", err)
			return exitFailed
		}
		if !key.PublicKey().Equals(want) {
			fmt.Fprintln(errw, "error: the gateway keypair is not the public key of CB_ANCHOR_PUBKEY; refused")
			return exitFailed
		}
	}
	chain, err := newChain(rpcURL)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	st, err := openDB(getenv)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	defer st.Close()

	svc := &anchor.Service{Chain: chain, Signer: key, Ledger: st, Cluster: "devnet"}
	n, err := svc.AnchorPending(ctx)
	fmt.Fprintf(out, "anchors stored: %d (signer %s, devnet)\n", n, key.PublicKey())
	if err != nil {
		fmt.Fprintln(errw, "stopped at the first error:", err)
		return exitFailed
	}
	return exitOK
}

// printLinks shows where each transaction of the record can be seen. The
// signature is accepted only if it parses, so the database cannot put
// arbitrary text in the link.
func printLinks(ctx context.Context, st *store.Store, id string, out io.Writer) {
	link := func(label, recordID string) {
		rec, err := st.GetEvidence(ctx, recordID)
		if err != nil {
			return
		}
		s, _ := rec.Body["signature"].(string)
		if sig, err := solana.SignatureFromBase58(s); err == nil {
			fmt.Fprintf(out, "%s: https://explorer.solana.com/tx/%s?cluster=devnet\n", label, sig)
		}
	}
	link("anchor", anchor.AnchorID(id))
	link("transfer", anchor.ExecutionID(id))
	link("transfer", id) // when the record itself is an execution
}

func cmdVerify(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	offline := false
	var id string
	for _, a := range args {
		switch {
		case a == "--offline":
			offline = true
		case strings.HasPrefix(a, "-") || id != "":
			return usage(errw)
		default:
			id = a
		}
	}
	if id == "" {
		return usage(errw)
	}
	signer, err := pubkeyFromEnv(getenv)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitIncomplete
	}
	opt := verify.Options{Signer: signer}
	// Optional second trust root: the wallet that may have sent a transfer.
	if v := strings.TrimSpace(getenv("CB_EXECUTOR_PUBKEY")); v != "" {
		if opt.Executor, err = solana.PublicKeyFromBase58(v); err != nil {
			fmt.Fprintln(errw, "error: invalid CB_EXECUTOR_PUBKEY")
			return exitIncomplete
		}
	}
	if !offline {
		rpcURL := strings.TrimSpace(getenv("SOLANA_RPC_URL"))
		if rpcURL == "" {
			fmt.Fprintln(errw, "error: SOLANA_RPC_URL missing (or use --offline, which checks less)")
			return exitIncomplete
		}
		if opt.Chain, err = newChain(rpcURL); err != nil {
			fmt.Fprintln(errw, "error:", err)
			return exitIncomplete
		}
	}
	st, err := openDB(getenv)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitIncomplete
	}
	defer st.Close()

	vctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	rep := verify.Verify(vctx, st, id, opt)
	for _, c := range rep.Checks {
		fmt.Fprintf(out, "[%-7s] %s: %s\n", c.Status, c.Name, c.Detail)
	}
	printLinks(vctx, st, id, out)
	v := rep.Verdict()
	fmt.Fprintf(out, "\nverdict: %s\n", v)
	if v == verify.VerifiedOffline {
		fmt.Fprintln(out, "warning: offline mode does not query the network; a record and an anchor forged together only fail online")
	}
	fmt.Fprintln(out, "Powered by CoinGecko API")
	switch v {
	case verify.Verified, verify.VerifiedOffline:
		return exitOK
	case verify.Failed:
		return exitFailed
	}
	return exitIncomplete
}
