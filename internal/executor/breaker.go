package executor

import (
	"context"
	"fmt"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/evidence"
)

// breakerAllows refuses to move funds of an asset whose breaker is open right
// now: the market may have broken between the approval and the execution.
func (e *Executor) breakerAllows(ctx context.Context, rec *evidence.Record) error {
	intent, _ := rec.Body["intent"].(map[string]any)
	asset, _ := intent["asset"].(string)
	st, err := breaker.LoadState(ctx, e.Evidence, asset)
	if err != nil {
		return fmt.Errorf("%w: breaker state unreadable: %v", ErrRefused, err)
	}
	if st.State == breaker.Open {
		return fmt.Errorf("%w: the circuit breaker of %s is open", ErrRefused, asset)
	}
	return nil
}
