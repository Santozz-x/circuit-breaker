package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
)

const maxReplayFile = 8 << 20

// cmdBreaker shows the stored state, or replays the rules over past candles.
func cmdBreaker(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	or := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	status := len(args) == 1 && args[0] == "status"
	if !status && !(len(args) == 3 && args[0] == "replay") {
		return usage(errw)
	}
	fail := func(err error) int {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	pol, err := policy.LoadFile(or("CB_POLICY", "config/policy.yaml"))
	if err != nil {
		return fail(err)
	}
	rules, on := pol.BreakerRules()
	if !on {
		return fail(fmt.Errorf("the policy has no breaker block"))
	}
	if status {
		st, err := openDB(getenv)
		if err != nil {
			return fail(err)
		}
		defer st.Close()
		for _, sym := range pol.Assets {
			m, err := breaker.LoadState(ctx, st, sym)
			if err != nil {
				return fail(err)
			}
			since := "never moved"
			if !m.Since.IsZero() {
				since = "since " + m.Since.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(out, "%s: %s (%s)\n", sym, m.State, since)
		}
		return exitOK
	}

	reg, err := market.LoadRegistry(or("CB_ASSETS", "config/assets.json"))
	if err != nil {
		return fail(err)
	}
	asset, err := reg.BySymbol(args[1])
	if err != nil {
		return fail(err)
	}
	f, err := os.Open(args[2])
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxReplayFile+1))
	if err != nil || len(body) > maxReplayFile {
		return fail(fmt.Errorf("unreadable or too large: %s", args[2]))
	}
	cs, err := breaker.ParseCandles(&coingecko.CallRecord{Status: 200, Body: body}, asset.MainnetMint)
	if err != nil {
		return fail(err)
	}
	at := func(sec int64) string { return time.Unix(sec, 0).UTC().Format("2006-01-02 15:04Z") }
	fmt.Fprintf(out, "REPLAY of recorded history, not live data. %s, %d candles of 5 min, %s to %s\n",
		asset.Symbol, len(cs), at(cs[0].Time), at(cs[len(cs)-1].Time))
	fmt.Fprintln(out, "Source: Coingecko pool OHLCV. History has no pool reserve, so that rule is not exercised.")
	steps := breaker.Replay(rules, cs)
	for _, s := range steps {
		fmt.Fprintf(out, "REPLAY %s  %s -> %s", s.At.Format("2006-01-02 15:04Z"), s.From, s.To)
		for _, a := range s.Reading.Anomalies {
			fmt.Fprintf(out, "\n         %s: %s", a.Code, a.Detail)
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "%d change(s) of state\n", len(steps))
	fmt.Fprintln(out, "Powered by CoinGecko API")
	return exitOK
}
