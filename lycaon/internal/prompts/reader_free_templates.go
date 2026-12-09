package prompts

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// ReaderFreeKind is how a guidance template renders without a reader.
type ReaderFreeKind string

const (
	// ReaderFreeUtility is a zero-tool model utility prompt.
	ReaderFreeUtility ReaderFreeKind = "utility"
	// ReaderFreeStructuralGuidance is a structural guidance fragment.
	ReaderFreeStructuralGuidance ReaderFreeKind = "structural_guidance"
	// ReaderFreeStructuralInject is a structural inject.
	ReaderFreeStructuralInject ReaderFreeKind = "structural_inject"
)

// ReaderFreeKinds lists every reader-free template kind.
func ReaderFreeKinds() []ReaderFreeKind {
	return []ReaderFreeKind{ReaderFreeUtility, ReaderFreeStructuralGuidance, ReaderFreeStructuralInject}
}

type readerFreeTemplatesFile struct {
	Templates map[string]ReaderFreeKind `yaml:"templates"`
}

// parseReaderFreeTemplates decodes the catalog, refusing unknown keys, kinds
// and blank refs.
func parseReaderFreeTemplates(data []byte) (map[string]ReaderFreeKind, error) {
	var doc readerFreeTemplatesFile
	if err := config.DecodeYAML(data, &doc); err != nil {
		return nil, fmt.Errorf("reader-free templates: %w", err)
	}
	out := make(map[string]ReaderFreeKind, len(doc.Templates))
	for ref, kind := range doc.Templates {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" || trimmed != ref {
			return nil, fmt.Errorf("reader-free templates: invalid ref %q", ref)
		}
		if !slices.Contains(ReaderFreeKinds(), kind) {
			return nil, fmt.Errorf("reader-free templates: %q has unknown kind %q", ref, kind)
		}
		out[ref] = kind
	}
	return out, nil
}

// readerFreeTemplates loads the shipped catalog once. A catalog that fails to
// load declares nothing, so every template then needs a reader.
var readerFreeTemplates = sync.OnceValues(func() (map[string]ReaderFreeKind, error) {
	data, err := config.Read(config.ReaderFreeTemplates)
	if err != nil {
		return nil, fmt.Errorf("reader-free templates: %w", err)
	}
	return parseReaderFreeTemplates(data)
})

// ReaderFreeTemplatesErr reports whether the reader-free template catalog loaded.
func ReaderFreeTemplatesErr() error {
	_, err := readerFreeTemplates()
	return err
}

// ReaderFreeTemplates returns the sorted refs declared with kind.
func ReaderFreeTemplates(kind ReaderFreeKind) []string {
	templates, _ := readerFreeTemplates()
	var out []string
	for ref, k := range templates {
		if k == kind {
			out = append(out, ref)
		}
	}
	slices.Sort(out)
	return out
}

func isReaderFreeTemplate(ref string, kind ReaderFreeKind) bool {
	templates, _ := readerFreeTemplates()
	k, ok := templates[strings.TrimSpace(ref)]
	return ok && k == kind
}

// ZeroToolUtilityTemplates returns the sorted zero-tool utility prompt refs.
func ZeroToolUtilityTemplates() []string { return ReaderFreeTemplates(ReaderFreeUtility) }

// IsZeroToolUtilityTemplate reports whether ref is a declared zero-tool utility prompt.
func IsZeroToolUtilityTemplate(ref string) bool { return isReaderFreeTemplate(ref, ReaderFreeUtility) }

// StructuralGuidanceFragments returns the sorted structural guidance refs.
func StructuralGuidanceFragments() []string {
	return ReaderFreeTemplates(ReaderFreeStructuralGuidance)
}

// IsStructuralGuidanceFragment reports whether ref is a declared structural guidance fragment.
func IsStructuralGuidanceFragment(ref string) bool {
	return isReaderFreeTemplate(ref, ReaderFreeStructuralGuidance)
}

// StructuralInjectFragments returns the sorted structural inject refs.
func StructuralInjectFragments() []string { return ReaderFreeTemplates(ReaderFreeStructuralInject) }

// IsStructuralInjectFragment reports whether ref is a declared structural inject.
func IsStructuralInjectFragment(ref string) bool {
	return isReaderFreeTemplate(ref, ReaderFreeStructuralInject)
}
