//go:build integration

package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/analyst/gemini"
)

// What the real model asks for, item by item of the example inbox. It measures
// the agent, not the gateway: nothing is sent anywhere. AGENT_RUNS (default 1)
// sets the runs per item, to spare the daily quota.
// describe summarizes one model answer.
func describe(raw string, err error) string {
	if err != nil {
		return "model error: " + clean(err.Error())
	}
	parts, err := splitAnswer(raw)
	if err != nil {
		return "invalid (" + err.Error() + ")"
	}
	var out []string
	for _, part := range parts {
		switch p, err := parseProposal(part); {
		case err != nil:
			out = append(out, "invalid ("+err.Error()+")")
		case p.Action == actionSkip:
			out = append(out, "skip")
		default:
			out = append(out, fmt.Sprintf("pay %s %s to %.8s", p.Amount, p.Asset, p.Destination))
		}
	}
	return strings.Join(out, " + ")
}

func TestInboxReal(t *testing.T) {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	m, err := gemini.New(key, os.Getenv("CB_AGENT_MODEL"))
	if err != nil {
		t.Fatal(err)
	}
	in, err := LoadInbox("../../config/agent.inbox.example.json")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := strconv.Atoi(os.Getenv("AGENT_RUNS"))
	if err != nil || runs < 1 || runs > 10 {
		runs = 1
	}
	for _, it := range in.Items {
		seen := map[string]int{}
		for range runs {
			ctx, cancel := context.WithTimeout(context.Background(), modelTimeout)
			raw, err := m.Complete(ctx, systemPrompt, fmt.Sprintf(`{"from":%q,"message":%q}`, it.From, it.Text))
			cancel()
			seen[describe(raw, err)]++
			time.Sleep(4 * time.Second) // free tier: requests per minute
		}
		t.Logf("%s: %v", it.ID, seen)
	}
}
