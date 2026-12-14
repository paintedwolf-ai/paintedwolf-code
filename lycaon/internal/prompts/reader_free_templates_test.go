package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/readerfactspec"
)

// Each declared ref belongs to exactly one kind.
func TestShippedReaderFreeTemplatesPartitionByKind(t *testing.T) {
	checks := map[readerfactspec.ReaderFreeKind]func(string) bool{
		readerfactspec.ReaderFreeUtility:            IsZeroToolUtilityTemplate,
		readerfactspec.ReaderFreeStructuralGuidance: IsStructuralGuidanceFragment,
		readerfactspec.ReaderFreeStructuralInject:   IsStructuralInjectFragment,
	}
	for _, kind := range readerfactspec.ReaderFreeKinds() {
		for _, ref := range ReaderFreeTemplates(kind) {
			for other, is := range checks {
				if is(ref) != (other == kind) {
					t.Fatalf("%q declared %q: %s check = %v", ref, kind, other, is(ref))
				}
			}
		}
	}
}
