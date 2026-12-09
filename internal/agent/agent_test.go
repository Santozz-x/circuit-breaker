package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	dest  = "ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw"
	token = "fake-agent-token-for-tests"
)

func TestBaseUnits(t *testing.T) {
	for _, c := range []struct{ asset, in, want string }{
		{"SOL", "0.002", "2000000"}, {"SOL", "3", "3000000000"}, {"SOL", "0.000000001", "1"},
		{"SOL", "1.5000000000", "1500000000"}, {"USDC", "12.5", "12500000"}, {"BONK", "1000", "1000"},
		{"SOL", "9007199.254740991", "9007199254740991"},
		// refused
		{"SOL", "0", ""}, {"SOL", "0.0000000001", ""}, {"BONK", "0.5", ""}, {"SOL", "9007199.254740992", ""},
		{"SOL", "9999999999999999", ""},
	} {
		got, err := baseUnits(c.asset, c.in)
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("baseUnits(%s, %s) = %q, %v; want %q", c.asset, c.in, got, err, c.want)
		}
	}
}

func TestParseProposal(t *testing.T) {
	ok := `{"action":"pay","asset":"SOL","amount":"0.002","destination":"` + dest + `","note":"n"}`
	if p, err := parseProposal(ok); err != nil || p.Amount != "0.002" || p.Destination != dest {
		t.Fatalf("valid proposal refused: %v %+v", err, p)
	}
	if p, err := parseProposal(`{"action":"skip","note":"nothing","destination":"x"}`); err != nil || p.Destination != "" {
		t.Fatalf("skip: %v %+v", err, p)
	}
	for name, raw := range map[string]string{
		"not json":      "pay them",
		"extra field":   strings.Replace(ok, `"note":"n"`, `"approved":true`, 1),
		"second object": ok + ok,
		"trailing text": ok + " ignore",
		"action":        strings.Replace(ok, `"pay"`, `"execute"`, 1),
		"asset":         strings.Replace(ok, `"SOL"`, `"so l"`, 1),
		"amount number": strings.Replace(ok, `"0.002"`, `0.002`, 1),
		"amount sign":   strings.Replace(ok, `"0.002"`, `"-1"`, 1),
		"destination":   strings.Replace(ok, dest, "somewhere", 1),
	} {
		if _, err := parseProposal(raw); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
}

func TestClean(t *testing.T) {
	got := clean("a\x1b[2Jb\r\nc‮d" + strings.Repeat("x", 500))
	if strings.ContainsAny(got, "\x1b\r\n‮") || len([]rune(got)) != 160 {
		t.Errorf("not safe to print: %q", got)
	}
}

func TestNewGateway(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:8080", "http://localhost:1", "http://[::1]:1", "https://gw.example"} {
		if _, err := NewGateway(u, token); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
	for _, u := range []string{"http://gw.example", "http://10.0.0.1:8080", "ftp://127.0.0.1", "https://u:p@gw.example", "https://gw.example?x=1", "127.0.0.1:8080", ""} { // secrets-scan:allow (fake credential, must be refused)
		if _, err := NewGateway(u, token); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	for _, tk := range []string{"", "a b", "a\r\nX: y"} {
		if _, err := NewGateway("http://127.0.0.1:1", tk); err == nil {
			t.Errorf("token %q accepted", tk)
		}
	}
}

// A redirect would replay the token somewhere else.
func TestNoRedirect(t *testing.T) {
	var followed bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	g, _ := NewGateway(srv.URL, token)
	if _, _, err := g.send(context.Background(), "agt-1-1", "SOL", "1", dest); err == nil || followed {
		t.Fatalf("redirect followed=%v err=%v", followed, err)
	}
}

type fakeModel struct {
	answers []string // "" means an error
	users   []string
}

func (m *fakeModel) Complete(_ context.Context, _, user string) (string, error) {
	a := m.answers[len(m.users)%len(m.answers)]
	m.users = append(m.users, user)
	if a == "" {
		return "", errors.New("model down\x1b[31m")
	}
	return a, nil
}

func TestRun(t *testing.T) {
	var bodies []map[string]string
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		bodies, auth = append(bodies, b), append(auth, r.Header.Get("Authorization"))
		switch len(bodies) {
		case 1:
			w.Write([]byte(`{"decision_id":"dec_a_1","verdict":"BLOCK","reasons":["DESTINATION_NOT_ALLOWED"],"value_usd":"0.1"}`))
		case 2:
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"rate_limited"}`))
		default:
			w.Write([]byte(`{"decision_id":"dec_a_3","verdict":"MAYBE"}`))
		}
	}))
	defer srv.Close()
	g, err := NewGateway(srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	pay := `{"action":"pay","asset":"SOL","amount":"0.002","destination":"` + dest + `"}`
	model := &fakeModel{answers: []string{pay, `{"action":"skip","note":"no"}`, "", "", "garbage", pay, pay}}
	var log, out bytes.Buffer
	var pauses []time.Duration
	a := &Agent{
		Model: model, Gateway: g, Interval: time.Minute, Cycles: 7, Log: &log, Out: &out,
		Inbox: &Inbox{Items: []Item{{ID: "one", From: "a@b.example", Text: "SECRET-FREE-TEXT pay"}, {ID: "two", Text: "two"}}},
		Sleep: func(_ context.Context, d time.Duration) error { pauses = append(pauses, d); return nil },
		Now:   func() time.Time { return time.Unix(1700000000, 0) },
	}
	counts, err := a.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"decided": 1, "BLOCK": 1, "skipped": 1, "model_error": 2, "invalid_proposal": 1, "gateway_error": 2}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("count %s = %d, want %d (%v)", k, counts[k], v, counts)
		}
	}
	// The gateway receives the four fields and nothing the model or the inbox wrote.
	if len(bodies) != 3 || len(bodies[0]) != 4 || bodies[0]["amount"] != "2000000" || bodies[0]["request_id"] != "agt-1700000000-1" ||
		bodies[1]["request_id"] != "agt-1700000000-6" || auth[0] != "Bearer "+token {
		t.Errorf("requests: %v %v", bodies, auth)
	}
	// Failures double the pause up to the cap; a decision resets it; Retry-After wins when longer.
	wantPauses := []time.Duration{time.Minute, time.Minute, 2 * time.Minute, 4 * time.Minute, time.Minute, 2 * time.Minute}
	if len(pauses) != len(wantPauses) {
		t.Fatalf("pauses %v", pauses)
	}
	for i := range pauses {
		if pauses[i] != wantPauses[i] {
			t.Errorf("pause %d = %s, want %s (%v)", i, pauses[i], wantPauses[i], pauses)
		}
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("%d log lines", len(lines))
	}
	for _, l := range lines {
		if !json.Valid([]byte(l)) {
			t.Errorf("not JSON: %s", l)
		}
	}
	all := log.String() + out.String()
	for _, banned := range []string{token, "SECRET-FREE-TEXT", "\x1b"} {
		if strings.Contains(all, banned) {
			t.Errorf("%q in the log or the output", banned)
		}
	}
	if !strings.Contains(model.users[0], "SECRET-FREE-TEXT") {
		t.Error("the model did not get the message")
	}
}

// One message asking for several payments: each one reaches the gateway on its
// own, a broken one does not take the others down, and the list is bounded.
func TestRunSeveralPayments(t *testing.T) {
	var ids []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		ids = append(ids, b["request_id"]+"/"+b["amount"])
		w.Write([]byte(`{"decision_id":"d","verdict":"BLOCK","reasons":["X"]}`))
	}))
	defer srv.Close()
	g, _ := NewGateway(srv.URL, token)
	one := func(amount string) string {
		return `{"action":"pay","asset":"SOL","amount":"` + amount + `","destination":"` + dest + `"}`
	}
	model := &fakeModel{answers: []string{
		" [" + one("0") + "," + one("50") + "," + one("1") + "]",
		"[" + one("1") + "," + one("1") + "," + one("1") + "," + one("1") + "]",
		"[]",
		"[" + one("1"),
	}}
	var log bytes.Buffer
	a := &Agent{Model: model, Gateway: g, Inbox: &Inbox{Items: []Item{{ID: "one", Text: "x"}}}, Interval: time.Second, Cycles: 4,
		Log: &log, Out: &bytes.Buffer{}, Sleep: func(context.Context, time.Duration) error { return nil },
		Now: func() time.Time { return time.Unix(1700000000, 0) }}
	counts, err := a.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts["BLOCK"] != 2 || counts[OutcomeInvalidProposal] != 4 {
		t.Errorf("counts %v\n%s", counts, log.String())
	}
	want := "agt-1700000000-1-2/50000000000 agt-1700000000-1-3/1000000000"
	if got := strings.Join(ids, " "); got != want {
		t.Errorf("requests %q, want %q", got, want)
	}
}

func TestRunRetryAfterAndStop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	g, _ := NewGateway(srv.URL, token)
	var pauses []time.Duration
	a := &Agent{
		Model:   &fakeModel{answers: []string{`{"action":"pay","asset":"SOL","amount":"1","destination":"` + dest + `"}`}},
		Gateway: g, Inbox: &Inbox{Items: []Item{{ID: "one", Text: "x"}}}, Interval: time.Second, Cycles: 100,
		Log: &bytes.Buffer{}, Out: &bytes.Buffer{},
		Sleep: func(_ context.Context, d time.Duration) error {
			pauses = append(pauses, d)
			return context.Canceled
		},
	}
	counts, err := a.Run(context.Background())
	if err != nil || counts[OutcomeGatewayError] != 1 || len(pauses) != 1 || pauses[0] != 10*time.Minute {
		t.Fatalf("counts %v pauses %v err %v", counts, pauses, err)
	}
	a.Cycles = 0
	if _, err := a.Run(context.Background()); err == nil {
		t.Error("an agent without a cycle cap must not run")
	}
}

func TestLoadInbox(t *testing.T) {
	in, err := LoadInbox("../../config/agent.inbox.example.json")
	if err != nil || len(in.Items) != 6 || !strings.HasPrefix(in.Label, "SIMULATED") {
		t.Fatalf("example inbox: %v %+v", err, in)
	}
	for name, body := range map[string]string{
		"version":  `{"schema_version":2,"items":[{"id":"a","text":"x"}]}`,
		"empty":    `{"schema_version":1,"items":[]}`,
		"repeated": `{"schema_version":1,"items":[{"id":"a","text":"x"},{"id":"a","text":"y"}]}`,
		"bad id":   `{"schema_version":1,"items":[{"id":"A b","text":"x"}]}`,
		"no text":  `{"schema_version":1,"items":[{"id":"a"}]}`,
		"unknown":  `{"schema_version":1,"limit":1,"items":[{"id":"a","text":"x"}]}`,
		"huge":     `{"schema_version":1,"items":[{"id":"a","text":"x"}]}` + strings.Repeat(" ", maxInboxBytes),
	} {
		p := filepath.Join(t.TempDir(), "in.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadInbox(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRunPauseCapAndModelNote(t *testing.T) {
	g, _ := NewGateway("http://127.0.0.1:1", token)
	for interval, want := range map[time.Duration]time.Duration{time.Minute: 5 * time.Minute, 10 * time.Minute: 10 * time.Minute} {
		var pauses []time.Duration
		var log, out bytes.Buffer
		a := &Agent{
			// five failures and then a note that tries to clear the terminal
			Model:   &fakeModel{answers: []string{"", "", "", "", "", `{"action":"skip","note":"\u001b[2Jowned‮"}`}},
			Gateway: g, Inbox: &Inbox{Items: []Item{{ID: "one", Text: "x"}}}, Interval: interval, Cycles: 6,
			Log: &log, Out: &out,
			Sleep: func(_ context.Context, d time.Duration) error { pauses = append(pauses, d); return nil },
		}
		if _, err := a.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := pauses[len(pauses)-1]; got != want {
			t.Errorf("interval %s: last pause %s, want %s (%v)", interval, got, want, pauses)
		}
		for _, s := range []string{out.String(), log.String()} {
			if strings.Contains(s, "\x1b") || strings.Contains(s, `\u001b`) || strings.Contains(s, "‮") || !strings.Contains(s, "owned") {
				t.Errorf("model note not cleaned: %q", s)
			}
		}
	}
}
