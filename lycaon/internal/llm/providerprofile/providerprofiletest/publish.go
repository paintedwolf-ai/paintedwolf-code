// Package providerprofiletest provides test-scoped helpers for publishing
// process-wide catalog rules with automatic restoration of the prior snapshot.
package providerprofiletest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// Publish installs a catalog-rules generation for the duration of t and
// restores the previously active snapshot on cleanup.
func Publish(
	t testing.TB,
	namespaces []providerkind.ModelIDNamespace,
	thinking []modelinfo.ThinkingRule,
	cutoffs []modelinfo.CutoffRule,
	promptCache []providerprofile.PromptCacheRule,
) *providerprofile.CatalogRules {
	t.Helper()
	RestoreOnCleanup(t)
	return providerprofile.PublishCatalogRules(namespaces, thinking, cutoffs, promptCache)
}

// RestoreOnCleanup captures the active catalog-rules snapshot and restores it
// through PublishCatalogSnapshot when t completes.
func RestoreOnCleanup(t testing.TB) {
	t.Helper()
	prev := providerprofile.ActiveCatalogRules()
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prev) })
}
