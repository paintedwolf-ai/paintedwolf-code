package pythoncatalog

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed distribution_guidance.yaml
var distributionGuidanceYAML []byte

// substituteAbsence is how a substitute's diagnostic describes the missing name.
type substituteAbsence string

const (
	absenceNotInstalled substituteAbsence = "not_installed"
	absenceOmitted      substituteAbsence = "omitted"
)

var absenceWording = map[substituteAbsence]string{
	absenceNotInstalled: "is not installed in",
	absenceOmitted:      "is omitted from",
}

type distributionHelp struct {
	Text                   string `yaml:"text"`
	ManagedRequestGuidance string `yaml:"managed_request_guidance"`
}

type substitute struct {
	Requested                []string          `yaml:"requested"`
	Absence                  substituteAbsence `yaml:"absence"`
	AvailableImports         []string          `yaml:"available_imports"`
	AvailableStdlib          []string          `yaml:"available_stdlib"`
	Suggestion               string            `yaml:"suggestion"`
	ManagedRequestSuggestion string            `yaml:"managed_request_suggestion"`
}

// distributionGuidance is the discovery copy distribution_guidance.yaml declares.
type distributionGuidance struct {
	Summaries     map[string]string           `yaml:"summaries"`
	Guidance      map[string]distributionHelp `yaml:"guidance"`
	ImportAliases map[string]string           `yaml:"import_aliases"`
	Substitutes   []substitute                `yaml:"substitutes"`
	substituteFor map[string]int
}

var loadDistributionGuidance = sync.OnceValues(func() (distributionGuidance, error) {
	return parseDistributionGuidance(distributionGuidanceYAML)
})

func parseDistributionGuidance(data []byte) (distributionGuidance, error) {
	var out distributionGuidance
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&out); err != nil {
		return distributionGuidance{}, fmt.Errorf("distribution guidance: %w", err)
	}
	for name, summary := range out.Summaries {
		if name != NormalizeDistributionName(name) || strings.TrimSpace(summary) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: summary %q needs a normalized name and text", name)
		}
	}
	for name, help := range out.Guidance {
		if name != NormalizeDistributionName(name) || strings.TrimSpace(help.Text) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: guidance %q needs a normalized name and text", name)
		}
	}
	for alias, target := range out.ImportAliases {
		if alias != strings.ToLower(alias) || strings.TrimSpace(target) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: import alias %q needs a lowercase name and a target", alias)
		}
	}
	out.substituteFor = map[string]int{}
	for i, entry := range out.Substitutes {
		if _, ok := absenceWording[entry.Absence]; !ok || len(entry.Requested) == 0 || strings.TrimSpace(entry.Suggestion) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: substitute %d needs requested names, a declared absence and a suggestion", i)
		}
		for _, name := range entry.Requested {
			if _, dup := out.substituteFor[name]; dup || name != strings.ToLower(name) {
				return distributionGuidance{}, fmt.Errorf("distribution guidance: substitute name %q is repeated or not lowercase", name)
			}
			out.substituteFor[name] = i
		}
	}
	return out, nil
}

// mustDistributionGuidance returns the embedded guidance; it is validated by
// the package tests, so a load failure is a build defect.
func mustDistributionGuidance() distributionGuidance {
	guidance, err := loadDistributionGuidance()
	if err != nil {
		panic(err)
	}
	return guidance
}

// diagnoseSubstitute reports a requested name the image does not ship that a
// declared substitute covers.
func diagnoseSubstitute(manifest ImageManifest, trimmed string, managedRequestHelp bool) (Diagnostic, bool) {
	guidance := mustDistributionGuidance()
	lower := strings.ToLower(trimmed)
	i, ok := guidance.substituteFor[lower]
	if !ok {
		return Diagnostic{}, false
	}
	if _, shipped := manifest.FindByImport(lower); shipped {
		return Diagnostic{}, false
	}
	if _, shipped := manifest.FindDistribution(lower); shipped {
		return Diagnostic{}, false
	}
	entry := guidance.Substitutes[i]
	var available []string
	for _, name := range entry.AvailableImports {
		if _, shipped := manifest.FindByImport(name); shipped {
			available = append(available, name)
		}
	}
	available = append(available, entry.AvailableStdlib...)
	suggestion := entry.Suggestion
	if managedRequestHelp {
		suggestion += entry.ManagedRequestSuggestion
	}
	return Diagnostic{
		Kind:          DiagnosticMissingDistribution,
		Requested:     trimmed,
		Message:       fmt.Sprintf("Package or module %q %s the fixed Portable Python image.", trimmed, absenceWording[entry.Absence]),
		Available:     available,
		Suggestion:    suggestion,
		ExternalRoute: ExternalPythonRoute,
	}, true
}
