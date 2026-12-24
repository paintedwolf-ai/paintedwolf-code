package pythoncatalog

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
)

// The pack is the only source of examples: a replaced pack file leaves none
// but its own.
func TestExamplesComeOnlyFromThePack(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.PythonExamples: `examples:
  - id: staged
    title: Staged
    stdlib_module: json
    tasks: [staged task]
    snippet: staged()
`})
	manifest := DefaultLaunchManifest()
	if got := OnDemandExamples(); len(got) != 1 || got[0].ID != "staged" {
		t.Fatalf("examples beside the pack's: %+v", got)
	}
	if text, matched := RenderPackageExamples(manifest, ""); matched != 1 || strings.Count(text, "```python") != 1 {
		t.Fatalf("help prints %d examples beside the pack's:\n%s", matched, text)
	}
}

// An example is offered exactly while the image ships what it names.
func TestWithheldCapabilityTakesItsExamplesAway(t *testing.T) {
	t.Parallel()
	shipped := DefaultLaunchManifest()
	all := OnDemandExamples()
	for _, withheld := range all {
		manifest := shipped
		manifest.Distributions = slices.DeleteFunc(slices.Clone(shipped.Distributions), func(d DistributionRecord) bool {
			return d.NormalizedName == withheld.Distribution
		})
		manifest.StdlibCapabilities = slices.DeleteFunc(slices.Clone(shipped.StdlibCapabilities), func(name string) bool {
			return name == withheld.StdlibModule
		})
		for _, ex := range all {
			sameCapability := ex.Distribution == withheld.Distribution && ex.StdlibModule == withheld.StdlibModule
			want := !sameCapability && exampleAvailableInManifest(shipped, ex)
			text, _ := RenderPackageExamples(manifest, ex.ID)
			if got := strings.Contains(text, ex.Snippet); got != want {
				t.Errorf("%s with %s%s withheld: offered=%v want %v", ex.ID, withheld.Distribution, withheld.StdlibModule, got, want)
			}
		}
	}
}

// Names of distributions that other packages' texts use as ordinary words.
var ordinaryWords = []string{"markdown", "parse", "dns", "yaml"}

// mentionOf returns the first place where text lists d or names it as a word.
func mentionOf(d DistributionRecord, text string) string {
	entry := regexp.MustCompile(`(?m)^- ` + regexp.QuoteMeta(d.Name) + ` |[:;] ` + regexp.QuoteMeta(d.Imports[0]) + ` — `)
	if found := entry.FindString(text); found != "" {
		return found
	}
	var names []string
	for _, name := range append([]string{d.Name, d.NormalizedName}, d.Imports...) {
		if !slices.Contains(ordinaryWords, strings.ToLower(name)) {
			names = append(names, regexp.QuoteMeta(name))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return regexp.MustCompile(`(^|[^\w.-])(` + strings.Join(names, "|") + `)($|[^\w-])`).FindString(text)
}

// Neither the short summary, the full help nor any answer to a query names a
// distribution that the image lacks.
func TestWithheldDistributionIsNamedInNoHelp(t *testing.T) {
	t.Parallel()
	shipped := DefaultLaunchManifest()
	var queries []string
	for _, d := range shipped.Distributions {
		queries = append(queries, d.NormalizedName)
	}
	for _, ex := range OnDemandExamples() {
		queries = append(queries, ex.ID)
	}
	for _, withheld := range shipped.Distributions {
		manifest := shipped
		manifest.Distributions = slices.DeleteFunc(slices.Clone(shipped.Distributions), func(d DistributionRecord) bool {
			return d.NormalizedName == withheld.NormalizedName
		})
		texts := []string{RenderCompactDiscoverySummary(manifest), RenderPackageHelp(manifest)}
		for _, query := range queries {
			texts = append(texts, RenderTargetedHelp(manifest, query, true))
		}
		for _, text := range texts {
			if found := mentionOf(withheld, text); found != "" {
				t.Errorf("%s is withheld and still named %q:\n%s", withheld.Name, found, text)
			}
		}
	}
}

// An examples document breaking any declared rule is refused at load.
func TestExamplesRefuseInvalidDeclarations(t *testing.T) {
	const valid = "{id: a, title: A, distribution: a, tasks: [t], snippet: s}"
	if _, err := parseExamples([]byte("examples: [" + valid + "]\n")); err != nil {
		t.Fatalf("valid example refused: %v", err)
	}
	for name, entries := range map[string]string{
		"unknown field":     "{id: a, title: A, distribution: a, tasks: [t], snippet: s, extra: 1}",
		"no id":             "{title: A, distribution: a, tasks: [t], snippet: s}",
		"no tasks":          "{id: a, title: A, distribution: a, snippet: s}",
		"no snippet":        "{id: a, title: A, distribution: a, tasks: [t]}",
		"no capability":     "{id: a, title: A, tasks: [t], snippet: s}",
		"two capabilities":  "{id: a, title: A, distribution: a, stdlib_module: b, tasks: [t], snippet: s}",
		"unnormalized name": "{id: a, title: A, distribution: A_B, tasks: [t], snippet: s}",
		"repeated id":       valid + ", " + valid,
	} {
		if _, err := parseExamples([]byte("examples: [" + entries + "]\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
