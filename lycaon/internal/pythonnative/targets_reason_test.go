package pythonnative

import (
	"slices"
	"strings"
	"testing"
)

func TestSupportedPlatformsReasonDerivesFromShippingTargets(t *testing.T) {
	t.Parallel()

	platforms := SupportedPlatforms()
	for _, want := range []string{"darwin/arm64", "linux/amd64", "linux/arm64"} {
		if !slices.Contains(platforms, want) {
			t.Fatalf("SupportedPlatforms() = %v, missing %q", platforms, want)
		}
	}
	reason := supportedPlatformsReason()
	for _, p := range platforms {
		if !strings.Contains(reason, p) {
			t.Fatalf("supportedPlatformsReason() = %q, missing declared target %q", reason, p)
		}
	}
}
