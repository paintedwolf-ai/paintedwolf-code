package modelcall

import "context"

type attemptCaptureContextKey struct{}

// WithAttemptCapture binds a RequestControlCapture to ctx so transport-layer
// wrappers (such as Bedrock's HTTP client) can count the physical sends the
// SDK makes.
func WithAttemptCapture(ctx context.Context, capture *RequestControlCapture) context.Context {
	if capture == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptCaptureContextKey{}, capture)
}

// AttemptCaptureFromContext retrieves the capture bound by WithAttemptCapture.
func AttemptCaptureFromContext(ctx context.Context) *RequestControlCapture {
	if ctx == nil {
		return nil
	}
	capture, _ := ctx.Value(attemptCaptureContextKey{}).(*RequestControlCapture)
	return capture
}

// RecordPhysicalAttempt counts one physical transport send, independent of
// how many times the request was serialized.
func (c *RequestControlCapture) RecordPhysicalAttempt() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.physicalCount++
	c.mu.Unlock()
}

// SerializationCount returns how many times a request body was serialized.
func (c *RequestControlCapture) SerializationCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.attempts)
}

// PhysicalAttemptCount returns how many physical transport sends were attempted.
func (c *RequestControlCapture) PhysicalAttemptCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.physicalCount
}
