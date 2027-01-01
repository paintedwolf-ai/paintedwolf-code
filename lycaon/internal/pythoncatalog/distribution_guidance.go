package pythoncatalog

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
)

type distributionHelp struct {
	Text                   string `yaml:"text"`
	ManagedRequestGuidance string `yaml:"managed_request_guidance"`
}

// alternative is one thing the image may offer in place of a missing name.
type alternative struct {
	Distribution      string `yaml:"distribution"`
	StdlibModule      string `yaml:"stdlib_module"`
	Use               string `yaml:"use"`
	ManagedRequestUse string `yaml:"managed_request_use"`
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
	Requested    []string      `yaml:"requested"`
	Omitted      bool          `yaml:"omitted"`
	Alternatives []alternative `yaml:"alternatives"`
	Note         string        `yaml:"note"`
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
	Closest   helpPage `yaml:"closest"`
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
	Diagnostics    diagnosticTexts             `yaml:"diagnostics"`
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
		if len(entry.Requested) == 0 || len(entry.Alternatives) == 0 && strings.TrimSpace(entry.Note) == "" {
			return distributionGuidance{}, fmt.Errorf("distribution guidance: substitute %d needs requested names and an alternative or a note", i)
		}
		for _, offer := range entry.Alternatives {
			if (offer.Distribution == "") == (offer.StdlibModule == "") || offer.Use == "" && out.Summaries[offer.Distribution] == "" {
				return distributionGuidance{}, fmt.Errorf("distribution guidance: substitute %d needs a distribution or a stdlib_module and its use", i)
			}
		}
		for _, name := range entry.Requested {
			if _, dup := out.substituteFor[name]; dup || name != strings.ToLower(name) {
				return distributionGuidance{}, fmt.Errorf("distribution guidance: substitute name %q is repeated or not lowercase", name)
			}
			out.substituteFor[name] = i
		}
	}
	pages := []helpPage{out.Pages.Inventory, out.Pages.Summary, out.Pages.NoMatch, out.Pages.Closest, out.Pages.Packages, out.Pages.Example}
	for _, page := range append(pages, out.Diagnostics.required()...) {
		if page.template == nil {
			return distributionGuidance{}, errors.New("distribution guidance: every help page and diagnostic needs a template")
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
	text := guidance.Diagnostics.Missing
	if entry.Omitted {
		text.Message = guidance.Diagnostics.Omitted
	}
	out := text.diagnose(DiagnosticMissingDistribution, trimmed, nil)
	out.ExternalRoute = ExternalPythonRoute
	var alternatives []map[string]any
	for _, offer := range entry.Alternatives {
		name := offer.StdlibModule
		facts := map[string]any{"use": offer.Use}
		if offer.Distribution != "" {
			dist, shipped := manifest.FindDistribution(offer.Distribution)
			if !shipped {
				continue
			}
			name = dist.Imports[0]
			if offer.Use == "" {
				facts["use"] = guidance.taskSummary(manifest, offer.Distribution)
			}
		} else if !slices.Contains(manifest.StdlibCapabilities, offer.StdlibModule) {
			continue
		}
		if managedRequestHelp {
			facts["managed_use"] = offer.ManagedRequestUse
		}
		facts["import"] = name
		out.Available = append(out.Available, name)
		alternatives = append(alternatives, facts)
	}
	// Without anything to offer or a note, the general suggestion stays.
	if len(alternatives) > 0 {
		out.Suggestion = guidance.Diagnostics.Alternatives.render(map[string]any{"alternatives": alternatives, "note": entry.Note})
	} else if entry.Note != "" {
		out.Suggestion = entry.Note
	}
	return out, true
}
