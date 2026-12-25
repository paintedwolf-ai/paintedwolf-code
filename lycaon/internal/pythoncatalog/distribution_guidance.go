package pythoncatalog

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/config"
)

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

// remark is a phrase that is true only while the image ships another distribution.
type remark struct {
	With string `yaml:"with"`
	Text string `yaml:"text"`
}

func (r remark) valid() bool {
	return r == remark{} || r.With != "" && r.With == NormalizeDistributionName(r.With) && strings.TrimSpace(r.Text) != ""
}

func (r remark) in(manifest ImageManifest) string {
	if _, shipped := manifest.FindDistribution(r.With); !shipped {
		return ""
	}
	return r.Text
}

type substitute struct {
	Requested                []string          `yaml:"requested"`
	Absence                  substituteAbsence `yaml:"absence"`
	AvailableImports         []string          `yaml:"available_imports"`
	AvailableStdlib          []string          `yaml:"available_stdlib"`
	Suggestion               string            `yaml:"suggestion"`
	ManagedRequestSuggestion string            `yaml:"managed_request_suggestion"`
}

// highlightGroup is one line of the short summary.
type highlightGroup struct {
	Title         string   `yaml:"title"`
	Distributions []string `yaml:"distributions"`
}

type helpPages struct {
	Inventory helpPage `yaml:"inventory"`
	Summary   helpPage `yaml:"summary"`
	NoMatch   helpPage `yaml:"no_match"`
	Packages  helpPage `yaml:"packages"`
	Example   helpPage `yaml:"example"`
}

// distributionGuidance is the discovery text the pack declares per distribution.
type distributionGuidance struct {
	Summaries      map[string]string           `yaml:"summaries"`
	SummaryRemarks map[string]remark           `yaml:"summary_remarks"`
	Guidance       map[string]distributionHelp `yaml:"guidance"`
	ImportAliases  map[string]string           `yaml:"import_aliases"`
	Substitutes    []substitute                `yaml:"substitutes"`
	Highlights     []highlightGroup            `yaml:"highlights"`
	ExampleQueries []string                    `yaml:"example_queries"`
	Pages          helpPages                   `yaml:"pages"`
	substituteFor  map[string]int
}

func parseDistributionGuidance(data []byte) (distributionGuidance, error) {
	var out distributionGuidance
	if err := config.DecodeYAML(data, &out); err != nil {
		return distributionGuidance{}, fmt.Errorf("distribution guidance: %w", err)
	}
	for name, summary := range out.Summaries {
		if name != NormalizeDistributionName(name) || strings.TrimSpace(summary) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: summary %q needs a normalized name and text", name)
		}
	}
	for name, extra := range out.SummaryRemarks {
		if out.Summaries[name] == "" || extra == (remark{}) || !extra.valid() {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: remark on %q needs a summary, a distribution and text", name)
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
	for _, group := range out.Highlights {
		for _, name := range group.Distributions {
			if out.Summaries[name] == "" {
				return distributionGuidance{}, fmt.Errorf("distribution guidance: highlight %q needs a summary", name)
			}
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
	for _, page := range []helpPage{out.Pages.Inventory, out.Pages.Summary, out.Pages.NoMatch, out.Pages.Packages, out.Pages.Example} {
		if page.template == nil {
			return distributionGuidance{}, errors.New("distribution guidance: every help page needs a template")
		}
	}
	return out, nil
}

// taskSummary returns the discovery phrase of a normalized distribution name.
func (g distributionGuidance) taskSummary(manifest ImageManifest, name string) string {
	summary := g.Summaries[name]
	if extra := g.SummaryRemarks[name].in(manifest); extra != "" {
		summary += " " + extra
	}
	return summary
}

// diagnoseSubstitute reports a requested name the image does not ship that a
// declared substitute covers.
func diagnoseSubstitute(manifest ImageManifest, trimmed string, managedRequestHelp bool) (Diagnostic, bool) {
	guidance := mustHelpText().guidance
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
