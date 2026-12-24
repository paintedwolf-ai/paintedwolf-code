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
	Packages  helpPage `yaml:"packages"`
	Example   helpPage `yaml:"example"`
}

// distributionGuidance is the discovery text the pack declares per distribution.
type distributionGuidance struct {
	Summaries      map[string]string           `yaml:"summaries"`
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
	pages := []helpPage{out.Pages.Inventory, out.Pages.Summary, out.Pages.NoMatch, out.Pages.Packages, out.Pages.Example}
	for _, page := range append(pages, out.Diagnostics.required()...) {
		if page.template == nil {
			return distributionGuidance{}, errors.New("distribution guidance: every help page and diagnostic needs a template")
		}
	}
	return out, nil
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
		text = guidance.Diagnostics.Omitted
	}
	out := text.diagnose(DiagnosticMissingDistribution, trimmed, nil)
	out.ExternalRoute = ExternalPythonRoute
	for _, offer := range entry.Alternatives {
		facts := map[string]any{"import": offer.StdlibModule, "use": offer.Use}
		if offer.Distribution != "" {
			dist, shipped := manifest.FindDistribution(offer.Distribution)
			if !shipped {
				continue
			}
			facts["import"] = dist.Imports[0]
			if offer.Use == "" {
				facts["use"] = guidance.Summaries[offer.Distribution]
			}
		} else if !slices.Contains(manifest.StdlibCapabilities, offer.StdlibModule) {
			continue
		}
		if managedRequestHelp {
			facts["managed_use"] = offer.ManagedRequestUse
		}
		out.Available = append(out.Available, guidance.Diagnostics.Alternative.render(facts))
	}
	if entry.Note != "" || len(out.Available) > 0 {
		out.Suggestion = entry.Note
	}
	return out, true
}
