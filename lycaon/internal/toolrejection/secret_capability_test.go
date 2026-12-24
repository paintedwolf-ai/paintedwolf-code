package toolrejection

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
)

// A reference limit refusal carries the count and bound its policy copy names,
// however the limit error is wrapped.
func TestSecretReferenceLimitCarriesCountAndBound(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("resolve: %w", &secretcap.ReferenceLimitError{Count: 9, Limit: 8})
	reject, ok := SecretCapabilityReject(err)
	if !ok || reject.Code != policycode.SecretReferenceLimit || !reject.Retryable {
		t.Fatalf("reject = %+v, %v", reject, ok)
	}
	if reject.Data["secret_reference_count"] != 9 || reject.Data["secret_reference_limit"] != 8 {
		t.Fatalf("data = %+v", reject.Data)
	}
}
