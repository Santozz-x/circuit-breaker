// Package gemini implements analyst.Model over the Gemini REST API
// (generateContent). It is the only place that knows the provider and the only
// place that holds its key.
//
// Security rules, each pinned by a test:
//   - the key travels only in the x-goog-api-key header, never in a URL, and it
//     is scrubbed from every error and every body that ends up in one;
//   - the endpoint is a constant of the program: production configuration
//     cannot point the key at another host. Tests use WithBaseURL, which only
//     accepts https or a loopback address;
//   - redirects are not followed (a custom header would be replayed to the new
//     host);
//   - the model name is validated before it goes into a URL path;
//   - the response is read with a size limit, and anything that is not one
//     complete text answer is an error (the analyst turns errors into BLOCK).
package gemini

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
	"regexp"
	"strings"
	"time"
)

const (
	// Endpoint is the only host the key is ever sent to.
	Endpoint = "https://generativelanguage.googleapis.com/v1beta"
	// DefaultModel is the model with a complete injection-suite measurement on
	// the current prompt (docs/INJECTION.md) that was answering on 11 December,
	// and it honors responseMimeType.
	DefaultModel = "gemini-3.5-flash-lite"

	maxResponseBytes = 256 << 10
	maxOutputTokens  = 1024
	maxErrText       = 160

	// Measured on 2026-12-09: the free tier answers 503 "high demand" now and
	// then (1 call in 3 in a smoke test). One retry, only for 503 and 429; any
	// other answer is final. The analyst context bounds the total time.
	maxAttempts = 2
	retryPause  = 400 * time.Millisecond
)

var modelName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

// Client is an analyst.Model backed by Gemini.
type Client struct {
	key   string
	model string
	base  string
	http  *http.Client
}

// Option changes a Client (tests only; production uses the defaults).
type Option func(*Client) error

// WithBaseURL replaces the endpoint. It accepts https, or http on a loopback
// address (an httptest server), and nothing else.
func WithBaseURL(raw string) Option {
	return func(c *Client) error {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("gemini: invalid base URL")
		}
		switch u.Scheme {
		case "https":
		case "http":
			if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
				return errors.New("gemini: http is only accepted on a loopback address")
			}
		default:
			return errors.New("gemini: invalid base URL")
		}
		c.base = strings.TrimRight(raw, "/")
		return nil
	}
}

// New builds a client. The key is required; an empty model means DefaultModel.
func New(key, model string, opts ...Option) (*Client, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("gemini: API key missing")
	}
	if strings.ContainsAny(key, " \t\r\n\"'") {
		return nil, errors.New("gemini: API key has invalid characters")
	}
	if model == "" {
		model = DefaultModel
	}
	if !modelName.MatchString(model) {
		return nil, errors.New("gemini: invalid model name")
	}
	c := &Client{key: key, model: model, base: Endpoint}
	c.http = &http.Client{
		Timeout: 60 * time.Second, // the analyst context is the real bound
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, o := range opts {
		if err := o(c); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Name identifies the model in the evidence.
func (c *Client) Name() string { return "gemini:" + c.model }

type part struct {
	Text    string `json:"text,omitempty"`
	Thought bool   `json:"thought,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type request struct {
	SystemInstruction content   `json:"systemInstruction"`
	Contents          []content `json:"contents"`
	GenerationConfig  struct {
		Temperature      float64 `json:"temperature"`
		MaxOutputTokens  int     `json:"maxOutputTokens"`
		ResponseMimeType string  `json:"responseMimeType"`
	} `json:"generationConfig"`
}

type response struct {
	Candidates []struct {
		Content      *content `json:"content"`
		FinishReason string   `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Code    int    `json:"code"`
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"error"`
}

// Complete sends one prompt and returns the model text. Every failure is an
// error whose text never contains the key.
func (c *Client) Complete(ctx context.Context, system, user string) (string, error) {
	var rq request
	rq.SystemInstruction = content{Parts: []part{{Text: system}}}
	rq.Contents = []content{{Role: "user", Parts: []part{{Text: user}}}}
	rq.GenerationConfig.Temperature = 0
	rq.GenerationConfig.MaxOutputTokens = maxOutputTokens
	rq.GenerationConfig.ResponseMimeType = "application/json"
	body, err := json.Marshal(rq)
	if err != nil {
		return "", errors.New("gemini: could not encode the request")
	}
	// A fresh request per attempt: a request body can be read once.
	newReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			c.base+"/models/"+c.model+":generateContent", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", c.key)
		return req, nil
	}
	if _, err := newReq(); err != nil {
		return "", errors.New("gemini: could not build the request")
	}

	resp, err := c.do(ctx, newReq)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("gemini: request aborted: %w", ctx.Err())
		}
		return "", errors.New("gemini: request failed (network)")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", errors.New("gemini: could not read the response")
	}
	if len(raw) > maxResponseBytes {
		return "", errors.New("gemini: response above the size limit")
	}
	var out response
	jsonErr := json.Unmarshal(raw, &out)

	if resp.StatusCode != http.StatusOK {
		msg := ""
		if jsonErr == nil && out.Error != nil {
			msg = ": " + c.scrub(out.Error.Status+" "+out.Error.Message)
		}
		return "", fmt.Errorf("gemini: HTTP %d%s", resp.StatusCode, msg)
	}
	if jsonErr != nil {
		return "", errors.New("gemini: response is not valid JSON")
	}
	if out.PromptFeedback.BlockReason != "" {
		return "", fmt.Errorf("gemini: prompt blocked (%s)", c.scrub(out.PromptFeedback.BlockReason))
	}
	if len(out.Candidates) == 0 {
		return "", errors.New("gemini: no candidate in the response")
	}
	cand := out.Candidates[0]
	if cand.FinishReason != "STOP" {
		return "", fmt.Errorf("gemini: answer did not finish cleanly (%s)", c.scrub(cand.FinishReason))
	}
	if cand.Content == nil {
		return "", errors.New("gemini: empty answer")
	}
	var sb strings.Builder
	for _, p := range cand.Content.Parts {
		if !p.Thought {
			sb.WriteString(p.Text)
		}
	}
	if strings.TrimSpace(sb.String()) == "" {
		return "", errors.New("gemini: empty answer")
	}
	return sb.String(), nil
}

// do sends the request, retrying once on 503/429.
func (c *Client) do(ctx context.Context, newReq func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.http.Do(req)
		if err != nil || attempt >= maxAttempts ||
			(resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusTooManyRequests) {
			return resp, err
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		resp.Body.Close()
		select {
		case <-time.After(retryPause):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// scrub removes the key and bounds the text, for anything that comes from the
// network and ends up in an error.
func (c *Client) scrub(s string) string {
	s = strings.ReplaceAll(s, c.key, "[redacted]")
	s = strings.ToValidUTF8(s, "?")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxErrText {
		s = string(r[:maxErrText]) + "..."
	}
	return s
}
