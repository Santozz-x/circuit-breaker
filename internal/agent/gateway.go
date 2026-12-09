package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxReplyBytes = 64 << 10

// Gateway is the only door the agent has: POST /v1/requests with its own token.
type Gateway struct {
	url, token string
	http       *http.Client
}

// Reply is the part of the gateway answer the agent reports.
type Reply struct {
	DecisionID string   `json:"decision_id"`
	Verdict    string   `json:"verdict"`
	Reasons    []string `json:"reasons"`
	ValueUSD   string   `json:"value_usd"`
}

// NewGateway validates the address: the token travels in a header, so plain
// http is accepted on loopback only.
func NewGateway(raw, token string) (*Gateway, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("agent: invalid gateway URL")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("agent: the gateway URL must be https (http only on loopback)")
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("agent: token missing or malformed (CB_AGENT_TOKEN)")
	}
	return &Gateway{url: strings.TrimRight(raw, "/") + "/v1/requests", token: token, http: &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

// send posts one request. wait is how long the gateway asked the agent to hold
// off (rate limit).
func (g *Gateway) send(ctx context.Context, requestID, asset, amount, destination string) (*Reply, time.Duration, error) {
	body, err := json.Marshal(map[string]string{
		"request_id": requestID, "asset": asset, "amount": amount, "destination": destination,
	})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, errors.New("agent: could not build the request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.token)
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, 0, errors.New("agent: gateway unreachable")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return nil, 0, errors.New("agent: could not read the gateway answer")
	}
	if resp.StatusCode != http.StatusOK {
		var wait time.Duration
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && s <= 3600 {
			wait = time.Duration(s) * time.Second
		}
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return nil, wait, fmt.Errorf("agent: gateway answered HTTP %d %s", resp.StatusCode, clean(e.Error))
	}
	var out Reply
	if err := json.Unmarshal(raw, &out); err != nil || (out.Verdict != "APPROVE" && out.Verdict != "BLOCK") {
		return nil, 0, errors.New("agent: unexpected gateway answer")
	}
	return &out, 0, nil
}
