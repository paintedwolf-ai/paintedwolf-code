package prompts

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/readerfactspec"
)

// ReaderFreeTemplates returns the sorted refs declared with kind in
// platform/host/reader-free-templates.yaml (generated readerFreeTemplates).
func ReaderFreeTemplates(kind readerfactspec.ReaderFreeKind) []string {
	var out []string
	for ref, k := range readerFreeTemplates {
		if k == kind {
			out = append(out, ref)
		}
	}
	slices.Sort(out)
	return out
}

func isReaderFreeTemplate(ref string, kind readerfactspec.ReaderFreeKind) bool {
	k, ok := readerFreeTemplates[strings.TrimSpace(ref)]
	return ok && k == kind
}

// ZeroToolUtilityTemplates returns the sorted zero-tool utility prompt refs.
func ZeroToolUtilityTemplates() []string {
	return ReaderFreeTemplates(readerfactspec.ReaderFreeUtility)
}

// IsZeroToolUtilityTemplate reports whether ref is a declared zero-tool utility prompt.
func IsZeroToolUtilityTemplate(ref string) bool {
	return isReaderFreeTemplate(ref, readerfactspec.ReaderFreeUtility)
}

// StructuralGuidanceFragments returns the sorted structural guidance refs.
func StructuralGuidanceFragments() []string {
	return ReaderFreeTemplates(readerfactspec.ReaderFreeStructuralGuidance)
}

// IsStructuralGuidanceFragment reports whether ref is a declared structural guidance fragment.
func IsStructuralGuidanceFragment(ref string) bool {
	return isReaderFreeTemplate(ref, readerfactspec.ReaderFreeStructuralGuidance)
}

// StructuralInjectFragments returns the sorted structural inject refs.
func StructuralInjectFragments() []string {
	return ReaderFreeTemplates(readerfactspec.ReaderFreeStructuralInject)
}

// IsStructuralInjectFragment reports whether ref is a declared structural inject.
func IsStructuralInjectFragment(ref string) bool {
	return isReaderFreeTemplate(ref, readerfactspec.ReaderFreeStructuralInject)
}
