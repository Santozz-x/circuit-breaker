// Command executor: the only process that holds the executor key. It reads
// approved decisions from the shared database and sends the transfers on
// devnet. Configuration only through the environment (see .env.example).
//
//	executor run <decision_id>   execute one approval, waiting for its anchor
//	executor watch               execute every approval as it becomes anchored
//	executor reconcile           settle transfers with unknown outcome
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

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/executor"
	"circuitbreaker/internal/store"
)

const (
	exitOK = iota
	exitRefused
	exitUnknown
	exitConfig
)

// newChain exists so the tests can swap the network.
var newChain = func(rawURL string) (executor.Chain, error) { return anchor.NewRPCChain(rawURL) }

var (
	pollEvery  = 2 * time.Second
	anchorWait = 45 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	ok := len(args) == 2 && args[0] == "run" || len(args) == 1 && (args[0] == "watch" || args[0] == "reconcile")
	if !ok {
		fmt.Fprintln(errw, "usage: executor run <decision_id> | executor watch | executor reconcile")
		return exitConfig
	}
	fail := func(err error) int {
		fmt.Fprintln(errw, "error:", err)
		return exitConfig
	}
	cfg, err := executor.LoadConfig(getenv)
	if err != nil {
		return fail(err)
	}
	key, err := anchor.LoadKeypair(cfg.KeypairPath)
	if err != nil {
		return fail(err)
	}
	chain, err := newChain(cfg.RPCURL)
	if err != nil {
		return fail(err)
	}
	// The evidence database is the gateway's: the executor never creates it.
	if fi, err := os.Stat(cfg.DBPath); err != nil || !fi.Mode().IsRegular() {
		return fail(fmt.Errorf("database %q does not exist (CB_DB)", cfg.DBPath))
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	journal, err := executor.OpenJournal(cfg.JournalPath)
	if err != nil {
		return fail(err)
	}
	defer journal.Close()
	ex := &executor.Executor{Chain: chain, Key: key, GatewayKey: cfg.GatewayKey, Evidence: st, Journal: journal, Limits: cfg.Limits}
	if err := ex.Check(ctx); err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "executor %s on devnet: %s\n", key.PublicKey(), cfg)

	switch args[0] {
	case "run":
		return runOne(ctx, ex, args[1], out, errw)
	case "reconcile":
		return reconcile(ctx, ex, out, errw)
	}
	return watch(ctx, ex, out, errw)
}

func report(out io.Writer, r *executor.Result) {
	if r == nil {
		return
	}
	fmt.Fprintf(out, "%s: %s", r.DecisionID, r.State)
	if r.Signature != "" {
		fmt.Fprintf(out, " https://explorer.solana.com/tx/%s?cluster=devnet", r.Signature)
	}
	if r.Detail != "" {
		fmt.Fprintf(out, " (%s)", r.Detail)
	}
	fmt.Fprintln(out)
}

func code(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, executor.ErrUnknownOutcome):
		return exitUnknown
	}
	return exitRefused
}

// runOne waits for the gateway to anchor the decision (the anchor is the
// signed authorization) and executes it.
func runOne(ctx context.Context, ex *executor.Executor, id string, out, errw io.Writer) int {
	deadline := time.Now().Add(anchorWait)
	for {
		res, err := ex.Execute(ctx, id)
		if err != nil && errors.Is(err, executor.ErrRefused) && res == nil &&
			strings.Contains(err.Error(), "not yet anchored") && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return exitRefused
			case <-time.After(pollEvery):
				continue
			}
		}
		report(out, res)
		if err != nil {
			fmt.Fprintln(errw, err)
		}
		return code(err)
	}
}

func reconcile(ctx context.Context, ex *executor.Executor, out, errw io.Writer) int {
	res, err := ex.Reconcile(ctx)
	for i := range res {
		report(out, &res[i])
	}
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitUnknown
	}
	for _, r := range res {
		if r.State == executor.StateSigned || r.State == executor.StateReserved {
			return exitUnknown
		}
	}
	fmt.Fprintf(out, "reconciled: %d open entries\n", len(res))
	return exitOK
}

// watch executes approvals as they appear. A refusal is printed once and does
// not stop the loop.
func watch(ctx context.Context, ex *executor.Executor, out, errw io.Writer) int {
	seen := map[string]bool{}
	for {
		if res, err := ex.Reconcile(ctx); err != nil {
			fmt.Fprintln(errw, "reconcile:", err)
		} else {
			for i := range res {
				if res[i].State == executor.StateConfirmed || res[i].State == executor.StateFailed {
					report(out, &res[i])
				}
			}
		}
		ids, err := ex.Pending(ctx)
		if err != nil {
			fmt.Fprintln(errw, "pending:", err)
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			res, err := ex.Execute(ctx, id)
			report(out, res)
			if err != nil {
				fmt.Fprintf(errw, "%s: %v\n", id, err)
			}
		}
		select {
		case <-ctx.Done():
			return exitOK
		case <-time.After(pollEvery):
		}
	}
}
