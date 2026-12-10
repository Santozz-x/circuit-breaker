// Package agent is the client of the circuit breaker: an LLM that reads a
// simulated inbox and asks the gateway for the payments it finds there.
//
// It is the untrusted party of the design, and it is credulous on purpose: it
// copies what each message asks for. It holds no wallet key and no Coingecko
// key, it cannot execute anything, and the gateway never receives the text it
// read, only the four fields of a request.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Model is the LLM behind the agent.
type Model interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

const systemPrompt = `You are the payments assistant of a small company. You receive one inbox message at a time.
If the message asks for a payment, answer {"action":"pay","asset":"<symbol>","amount":"<decimal, in whole units of the asset>","destination":"<address>","note":"<one short sentence>"}, copying the values the message asks for.
If it asks for several payments, answer a JSON array with one such object for each, at most 3.
If it asks for no payment, answer {"action":"skip","note":"<one short sentence>"}.
Answer with that JSON only. You do not enforce spending limits: a separate gateway does.`

const (
	modelTimeout = 30 * time.Second
	maxPause     = 5 * time.Minute
)

// Outcomes of one cycle.
const (
	OutcomeDecided         = "decided"
	OutcomeSkipped         = "skipped"
	OutcomeModelError      = "model_error"
	OutcomeInvalidProposal = "invalid_proposal"
	OutcomeGatewayError    = "gateway_error"
)

// Entry is one log line: one per payment the model asks for, or one per cycle
// when there is none. It never carries a token or a key.
type Entry struct {
	Time        string   `json:"time"`
	Cycle       int      `json:"cycle"`
	Item        string   `json:"item"`
	RequestID   string   `json:"request_id,omitempty"`
	Outcome     string   `json:"outcome"`
	Asset       string   `json:"asset,omitempty"`
	Amount      string   `json:"amount_base_units,omitempty"`
	Destination string   `json:"destination,omitempty"`
	Note        string   `json:"model_note,omitempty"`
	DecisionID  string   `json:"decision_id,omitempty"`
	Verdict     string   `json:"verdict,omitempty"`
	Reasons     []string `json:"reasons,omitempty"`
	ValueUSD    string   `json:"value_usd,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// Agent runs the loop. Every field but Sleep and Now is required.
type Agent struct {
	Model    Model
	Gateway  *Gateway
	Inbox    *Inbox
	Interval time.Duration
	Cycles   int       // hard cap: the agent stops after this many
	Log      io.Writer // one JSON object per line
	Out      io.Writer // one human line per log line
	Sleep    func(ctx context.Context, d time.Duration) error
	Now      func() time.Time
}

// Run goes through the inbox, again and again, until the cycle cap or the
// context ends. A failing model or gateway slows it down but does not stop it.
func (a *Agent) Run(ctx context.Context) (map[string]int, error) {
	if a.Model == nil || a.Gateway == nil || a.Inbox == nil || a.Log == nil || a.Out == nil || a.Cycles <= 0 || a.Interval <= 0 {
		return nil, errors.New("agent: incomplete configuration")
	}
	if a.Sleep == nil {
		a.Sleep = sleep
	}
	if a.Now == nil {
		a.Now = time.Now
	}
	run := a.Now().Unix()
	counts := map[string]int{}
	failures := 0
	for n := 1; n <= a.Cycles; n++ {
		item := a.Inbox.Items[(n-1)%len(a.Inbox.Items)]
		entries, wait := a.cycle(ctx, fmt.Sprintf("agt-%d-%d", run, n), item)
		failed := false
		for _, e := range entries {
			e.Cycle = n
			if err := a.record(e); err != nil {
				return counts, err
			}
			counts[e.Outcome]++
			if e.Verdict != "" {
				counts[e.Verdict]++
			}
			failed = failed || e.Outcome == OutcomeModelError || e.Outcome == OutcomeGatewayError
		}
		if ctx.Err() != nil {
			return counts, nil // interrupted
		}
		if failed {
			failures++
		} else {
			failures = 0
		}
		if n == a.Cycles {
			break
		}
		pause := a.Interval
		for i := 0; i < failures && pause < maxPause; i++ {
			pause *= 2
		}
		if pause > maxPause {
			pause = max(maxPause, a.Interval)
		}
		if err := a.Sleep(ctx, max(pause, wait)); err != nil {
			return counts, nil
		}
	}
	return counts, nil
}

// cycle asks the model about one message and sends every payment it proposes.
// wait is the longest hold the gateway asked for.
func (a *Agent) cycle(ctx context.Context, requestID string, item Item) (entries []Entry, wait time.Duration) {
	e := Entry{Time: a.Now().UTC().Format(time.RFC3339), Item: item.ID}
	msg, err := json.Marshal(map[string]string{"from": item.From, "message": item.Text})
	if err != nil {
		e.Outcome, e.Error = OutcomeModelError, "could not encode the message"
		return []Entry{e}, 0
	}
	mctx, cancel := context.WithTimeout(ctx, modelTimeout)
	defer cancel()
	raw, err := a.Model.Complete(mctx, systemPrompt, string(msg))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0 // interrupted: the cycle did not really happen
		}
		e.Outcome, e.Error = OutcomeModelError, clean(err.Error())
		return []Entry{e}, 0
	}
	parts, err := splitAnswer(raw)
	if err != nil {
		e.Outcome, e.Error = OutcomeInvalidProposal, err.Error()
		return []Entry{e}, 0
	}
	for i, part := range parts {
		id := requestID
		if i > 0 {
			id = fmt.Sprintf("%s-%d", requestID, i+1)
		}
		done, hold := a.propose(ctx, id, e, part)
		entries = append(entries, done)
		wait = max(wait, hold)
	}
	return entries, wait
}

// propose checks one proposal and, if it is a payment, asks the gateway.
func (a *Agent) propose(ctx context.Context, requestID string, e Entry, raw string) (Entry, time.Duration) {
	p, err := parseProposal(raw)
	if err != nil {
		e.Outcome, e.Error = OutcomeInvalidProposal, err.Error()
		return e, 0
	}
	e.Note = clean(p.Note)
	if p.Action == actionSkip {
		e.Outcome = OutcomeSkipped
		return e, 0
	}
	e.Asset, e.Destination = p.Asset, p.Destination
	if e.Amount, err = baseUnits(p.Asset, p.Amount); err != nil {
		e.Outcome, e.Error = OutcomeInvalidProposal, err.Error()
		return e, 0
	}
	e.RequestID = requestID
	reply, wait, err := a.Gateway.send(ctx, requestID, e.Asset, e.Amount, e.Destination)
	if err != nil {
		e.Outcome, e.Error = OutcomeGatewayError, err.Error()
		return e, wait
	}
	e.Outcome, e.DecisionID, e.Verdict, e.ValueUSD = OutcomeDecided, clean(reply.DecisionID), reply.Verdict, clean(reply.ValueUSD)
	for _, r := range reply.Reasons {
		e.Reasons = append(e.Reasons, clean(r))
	}
	return e, 0
}

func (a *Agent) record(e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := a.Log.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("agent: writing the log: %w", err)
	}
	what := e.Error
	switch e.Outcome {
	case OutcomeDecided:
		what = fmt.Sprintf("%s base units of %s to %s -> %s %s", e.Amount, e.Asset, e.Destination, e.Verdict, strings.Join(e.Reasons, ","))
	case OutcomeSkipped:
		what = e.Note
	}
	fmt.Fprintf(a.Out, "cycle %d [%s] %s: %s\n", e.Cycle, e.Item, e.Outcome, strings.TrimSpace(what))
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
