package outboundhttp

import (
	"context"
	"time"
)

// TimeLimit is how long a request may take. The zero value is DefaultTimeout,
// which a computed limit can never become by being used up.
type TimeLimit struct {
	set   bool
	limit time.Duration
}

// Within limits a request to d. With nothing left, the request is not sent.
func Within(d time.Duration) TimeLimit { return TimeLimit{set: true, limit: d} }

// Duration is what the limit allows, at most MaxTimeout, or the error of a limit
// that is used up.
func (l TimeLimit) Duration() (time.Duration, error) {
	if !l.set {
		return DefaultTimeout, nil
	}
	if l.limit <= 0 {
		return 0, context.DeadlineExceeded
	}
	return min(l.limit, MaxTimeout), nil
}
