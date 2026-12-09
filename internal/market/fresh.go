package market

import (
	"fmt"
	"time"
)

// Violation is a stable reason for refusing data because of freshness.
type Violation struct {
	Code   string        // STALE_DATA, MISSING_TIMESTAMP or FUTURE_TIMESTAMP
	Age    time.Duration // measured age (zero when there is no timestamp)
	Max    time.Duration
	Detail string
}

func (v *Violation) Error() string { return fmt.Sprintf("%s: %s", v.Code, v.Detail) }

// Freshness is the freshness rule for ONE kind of data. The policy defines one
// per kind (spot price, candle etc.); here the rule is only applied.
type Freshness struct {
	MaxAge        time.Duration // maximum accepted age (inclusive)
	MaxFutureSkew time.Duration // tolerance for a source clock that runs ahead
}

// Check measures the age by the timestamp the SOURCE reported. Data without a
// source timestamp is never treated as fresh: the instant at which we received
// the response only proves that the call was recent, not that the price is.
// It returns nil when the data is fresh.
func (f Freshness) Check(q *Quote, now time.Time) *Violation {
	if q.SourceTime == nil {
		return &Violation{Code: ReasonMissingTimestamp, Max: f.MaxAge,
			Detail: fmt.Sprintf("source %s does not report the timestamp of the data", q.Source)}
	}
	age := now.Sub(*q.SourceTime)
	if age < -f.MaxFutureSkew {
		return &Violation{Code: ReasonFutureTimestamp, Age: age, Max: f.MaxAge,
			Detail: fmt.Sprintf("source timestamp %s ahead of the local clock", (-age).Round(time.Second))}
	}
	if age > f.MaxAge {
		return &Violation{Code: ReasonStaleData, Age: age, Max: f.MaxAge,
			Detail: fmt.Sprintf("data is %s old, maximum %s", age.Round(time.Second), f.MaxAge)}
	}
	return nil
}
