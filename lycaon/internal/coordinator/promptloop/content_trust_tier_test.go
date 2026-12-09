package promptloop

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// For every declared trust tier, plus an empty and an undeclared one: a
// declared tier keeps its value, empty is unknown, and an undeclared tier is
// untrusted, never trusted.
func TestOARContentTrustTierRefusesUndeclaredTrust(t *testing.T) {
	for _, tier := range api.AllContentTrustTierValues() {
		if got := oarContentTrustTier(tier); got != string(tier) {
			t.Errorf("%q -> %q", tier, got)
		}
	}
	if got := oarContentTrustTier(""); got != string(api.ContentTrustTierUnknown) {
		t.Errorf("empty -> %q", got)
	}
	if got := oarContentTrustTier("vetted"); got != string(api.ContentTrustTierUntrusted) {
		t.Errorf("undeclared -> %q", got)
	}
}
