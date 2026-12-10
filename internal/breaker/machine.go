package breaker

import "time"

// States (they go into the evidence; do not rename).
const (
	Closed   = "CLOSED"    // normal operation
	Open     = "OPEN"      // every request for the asset is blocked
	HalfOpen = "HALF_OPEN" // only small operations, while the market is watched
)

// reserveWindow is how long a reserve stays as a reference.
const reserveWindow = time.Hour

// Point is one past reserve reading.
type Point struct {
	At      time.Time `json:"at"`
	Reserve string    `json:"reserve"`
}

// Machine is the persisted state of one asset.
type Machine struct {
	State    string    `json:"state"`
	Since    time.Time `json:"since"`
	Normal   int       `json:"normal"`   // normal readings counted while half-open
	Counted  time.Time `json:"counted"`  // when the last of them was counted
	Reserves []Point   `json:"reserves"` // recent reserve readings
}

// Transition is a change of state.
type Transition struct {
	From, To string
}

// ReserveRef is the highest reserve of the last hour.
func (m Machine) ReserveRef(now time.Time) string {
	best := ""
	for _, p := range m.Reserves {
		if now.Sub(p.At) <= reserveWindow && (best == "" || rat(p.Reserve).Cmp(rat(best)) > 0) {
			best = p.Reserve
		}
	}
	return best
}

// Next is the whole rule of transitions:
//
//	any state + anomaly           -> OPEN
//	OPEN      + normal            -> HALF_OPEN
//	HALF_OPEN + N normal readings -> CLOSED
//	any state + no reading        -> same state, the count restarts
//	any state + normal, degraded  -> same state, the count restarts
//
// reading nil means the data could not be used.
func Next(m Machine, r Rules, reading *Reading, reserve string, now time.Time) (Machine, *Transition) {
	from := m.State
	if from != Open && from != HalfOpen {
		from = Closed
	}
	m.State = from
	if reading == nil {
		m.Normal, m.Counted = 0, time.Time{}
		return m, nil
	}
	if reserve != "" {
		kept := m.Reserves[:0:0]
		for _, p := range m.Reserves {
			if now.Sub(p.At) <= reserveWindow {
				kept = append(kept, p)
			}
		}
		if n := len(kept); n == 0 || now.Sub(kept[n-1].At) >= spacing {
			kept = append(kept, Point{now.UTC(), reserve})
		}
		m.Reserves = kept
	}
	switch {
	case len(reading.Anomalies) > 0:
		m.State, m.Normal, m.Counted = Open, 0, time.Time{}
	case reading.Degraded: // weaker data may open the breaker, never close it
		m.Normal, m.Counted = 0, time.Time{}
	case from == Open:
		m.State, m.Normal, m.Counted = HalfOpen, 0, now.UTC()
	case from == HalfOpen:
		if now.Sub(m.Counted) >= spacing {
			m.Normal, m.Counted = m.Normal+1, now.UTC()
		}
		if m.Normal >= r.NormalToClose {
			m.State, m.Normal, m.Counted = Closed, 0, time.Time{}
		}
	}
	if m.State == from {
		return m, nil
	}
	m.Since = now.UTC()
	return m, &Transition{From: from, To: m.State}
}
