// Package readerfactspec holds the shapes of the bundled reader-fact and
// reader-free template catalogs (platform/host/reader-facts.yaml and
// platform/host/reader-free-templates.yaml). codegen-guidance-registry reads
// the catalogs with these shapes and generates the prompts package tables.
package readerfactspec

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
)

// Scalar describes one scalar reader fact declared in reader-facts.yaml.
type Scalar struct {
	Name   string `yaml:"name"`
	Type   string `yaml:"type"`
	States string `yaml:"states"`
}

// Family describes one reader-fact family declared in reader-facts.yaml.
type Family struct {
	Pattern string `yaml:"pattern"`
	Prefix  string `yaml:"-"`
	Nested  bool   `yaml:"-"`
	Over    string `yaml:"over"`
	Type    string `yaml:"type"`
	States  string `yaml:"states"`
}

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

// ParseReaderFreeTemplates decodes reader-free-templates.yaml, refusing
// unknown keys, unknown kinds and blank or padded refs.
func ParseReaderFreeTemplates(data []byte) (map[string]ReaderFreeKind, error) {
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
