package webresearch

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Point 3: Only a forbidden address maps to FETCH_URL_BLOCKED.
// A failed name lookup is not reachable; a cut-off lookup stays context.Canceled.
func TestMapFetchToolErrDistinguishesForbiddenUnreachableAndCutOff(t *testing.T) {
	t.Run("private address is forbidden", func(t *testing.T) {
		_, err := egress.ResolvePublicIPs(t.Context(), "10.0.0.1")
		mapped := mapFetchToolErr(err)
		reject := toolrejection.AsToolReject(mapped)
		if reject == nil || reject.Code != policycode.FetchUrlBlocked {
			t.Fatalf("private address mapped = %T (%v), want FETCH_URL_BLOCKED", mapped, mapped)
		}
	})

	t.Run("lookup failure is not forbidden", func(t *testing.T) {
		dnsErr := &egress.DestinationLookupError{
			Host:  "missing.invalid",
			Cause: &net.DNSError{Err: "no such host", Name: "missing.invalid", IsNotFound: true},
		}
		mapped := mapFetchToolErr(dnsErr)
		if reject := toolrejection.AsToolReject(mapped); reject != nil && reject.Code == policycode.FetchUrlBlocked {
			t.Fatalf("lookup failure wrongly mapped to FETCH_URL_BLOCKED: %v", mapped)
		}
		var gotDNS *net.DNSError
		if !errors.As(mapped, &gotDNS) {
			t.Fatalf("lookup failure lost DNS cause: %v", mapped)
		}
	})

	t.Run("cut-off lookup stays context.Canceled", func(t *testing.T) {
		canceled := &egress.DestinationLookupError{
			Host:  "login.example.com",
			Cause: context.Canceled,
		}
		mapped := mapFetchToolErr(canceled)
		if reject := toolrejection.AsToolReject(mapped); reject != nil {
			t.Fatalf("canceled lookup wrongly mapped to tool rejection %s: %v", reject.Code, mapped)
		}
		if !errors.Is(mapped, context.Canceled) {
			t.Fatalf("canceled lookup lost context.Canceled: %v", mapped)
		}
	})
}
