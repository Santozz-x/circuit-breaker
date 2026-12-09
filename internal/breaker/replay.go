package breaker

import "time"

// Step is one state change of a replay.
type Step struct {
	At time.Time
	Transition
	Reading *Reading
}

// Replay runs the same rules and machine over past candles (T4.6), as if the
// breaker had read the market when each candle closed. History has no pool
// reserve, so that rule is not exercised. It is never live data.
func Replay(r Rules, candles []Candle) []Step {
	var (
		m     Machine
		steps []Step
	)
	n := r.candleLimit()
	for i := range candles {
		from := i + 1 - n
		if from < 0 {
			from = 0
		}
		now := time.Unix(candles[i].Time+candleSeconds, 0).UTC()
		rd, err := Evaluate(r, &Observation{Candles: candles[from : i+1]}, "", now)
		if err != nil {
			continue // not enough history yet, or a gap
		}
		next, tr := Next(m, r, rd, "", now)
		m = next
		if tr != nil {
			steps = append(steps, Step{At: now, Transition: *tr, Reading: rd})
		}
	}
	return steps
}
