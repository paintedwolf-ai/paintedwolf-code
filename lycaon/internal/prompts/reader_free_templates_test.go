package prompts

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/readerfactspec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShippedReaderFreeTemplatesPartitionByKind(t *testing.T) {
	t.Parallel()
	raw, err := config.ReadEmbedded(config.ReaderFreeTemplates)
	testutil.FailErr(t, "read shipped template authorizations", err)
	declared, err := readerfactspec.ParseReaderFreeTemplates(raw)
	testutil.FailErr(t, "parse shipped template authorizations", err)
	checks := map[readerfactspec.ReaderFreeKind]func(string) bool{
		readerfactspec.ReaderFreeUtility:            IsZeroToolUtilityTemplate,
		readerfactspec.ReaderFreeStructuralGuidance: IsStructuralGuidanceFragment,
		readerfactspec.ReaderFreeStructuralInject:   IsStructuralInjectFragment,
	}
	kinds := readerfactspec.ReaderFreeKinds()
	if len(kinds) != len(checks) {
		t.Fatalf("reader-free kinds %v do not match the render paths", kinds)
	}
	for _, kind := range kinds {
		is := checks[kind]
		if is == nil || is("") || is("unregistered/template") {
			t.Fatalf("missing or permissive reader-free route for %q", kind)
		}
		var expected []string
		for ref, assigned := range declared {
			if assigned == kind {
				expected = append(expected, ref)
			}
			if is(ref) != (assigned == kind) {
				t.Errorf("%q assigned to %q routed incorrectly for %q", ref, assigned, kind)
			}
		}
		slices.Sort(expected)
		if got := ReaderFreeTemplates(kind); len(expected) == 0 || !slices.Equal(got, expected) {
			t.Errorf("reader-free %q roster %v, want %v", kind, got, expected)
		}
	}
}
