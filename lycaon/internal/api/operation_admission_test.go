package api

import (
	"net/http"
	"testing"

	"golang.org/x/time/rate"
)

func TestOperationLimiterIsTheDeclaredClass(t *testing.T) {
	s := &Server{rateLimits: newRateLimitState()}
	byClass := map[operationRateLimit]*rate.Limiter{
		rateLimitSessions: s.rateLimits.sessions,
		rateLimitPrompts:  s.rateLimits.prompts,
		rateLimitSource:   s.rateLimits.source,
		rateLimitEditor:   s.rateLimits.editor,
		rateLimitPresence: s.rateLimits.presence,
		rateLimitExempt:   nil,
	}
	for _, operation := range allGeneratedOperations {
		want, declared := byClass[operation.RateLimit]
		if !declared {
			if operation.RateLimit != "" {
				t.Fatalf("%s: undeclared rate class %q", operation.ID, operation.RateLimit)
			}
			switch operation.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				want = nil
			default:
				want = s.rateLimits.writes
			}
		}
		if got := s.operationLimiter(operation); got != want {
			t.Fatalf("%s (%s %s): limiter does not match its declaration", operation.ID, operation.Method, operation.RateLimit)
		}
	}
}

func TestBoundedControlReadsAreTheDeclaredRoutes(t *testing.T) {
	for _, operation := range allGeneratedOperations {
		if operation.BoundedControlRead && (operation.Method != http.MethodGet || !boundedControlReadPaths[operation.Path]) {
			t.Fatalf("%s: declared bounded control read is not admitted", operation.ID)
		}
	}
	for path := range boundedControlReadPaths {
		found := false
		for _, operation := range allGeneratedOperations {
			found = found || (operation.Path == path && operation.BoundedControlRead)
		}
		if !found {
			t.Fatalf("bounded control read %s has no declaration", path)
		}
	}
}
