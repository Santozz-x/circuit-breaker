// Command agent is the client agent of the demo (docs/AGENT.md): an LLM that
// reads a simulated inbox and asks the gateway to pay what it finds there.
//
// It reads only CB_AGENT_TOKEN, CB_GATEWAY_URL, GEMINI_API_KEY and
// CB_AGENT_MODEL. The token and the key come from the environment, never from
// flags, so they do not show in the process list.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"circuitbreaker/internal/agent"
	"circuitbreaker/internal/analyst/gemini"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer, opts ...gemini.Option) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(errw)
	inboxPath := fs.String("inbox", "config/agent.inbox.example.json", "simulated inbox")
	interval := fs.Duration("interval", 30*time.Second, "pause between cycles (at least 1s)")
	cycles := fs.Int("cycles", 120, "stop after this many cycles")
	logPath := fs.String("log", "data/agent/agent.jsonl", "log file, appended to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *interval < time.Second || *cycles < 1 || *cycles > 10000 {
		return errors.New("usage: agent [-inbox file] [-interval 30s] [-cycles 1..10000] [-log file]")
	}
	url := strings.TrimSpace(getenv("CB_GATEWAY_URL"))
	if url == "" {
		url = "http://127.0.0.1:8080"
	}
	gw, err := agent.NewGateway(url, strings.TrimSpace(getenv("CB_AGENT_TOKEN")))
	if err != nil {
		return err
	}
	model, err := gemini.New(getenv("GEMINI_API_KEY"), strings.TrimSpace(getenv("CB_AGENT_MODEL")), opts...)
	if err != nil {
		return err
	}
	inbox, err := agent.LoadInbox(*inboxPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*logPath), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(*logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()

	fmt.Fprintf(out, "agent on %s, %d item(s), every %s, at most %d cycles, log %s\n", model.Name(), len(inbox.Items), *interval, *cycles, *logPath)
	fmt.Fprintf(out, "%s\n", inbox.Label)
	a := &agent.Agent{Model: model, Gateway: gw, Inbox: inbox, Interval: *interval, Cycles: *cycles, Log: logf, Out: out}
	counts, err := a.Run(ctx)
	fmt.Fprintf(out, "done: approved=%d blocked=%d skipped=%d invalid_proposal=%d model_error=%d gateway_error=%d\n",
		counts["APPROVE"], counts["BLOCK"], counts[agent.OutcomeSkipped], counts[agent.OutcomeInvalidProposal],
		counts[agent.OutcomeModelError], counts[agent.OutcomeGatewayError])
	return err
}
