package pythoncatalog

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/testutil"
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
	shipped := lockedManifest(t)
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

// lockedManifest describes the image that the lock file builds.
func lockedManifest(t *testing.T) ImageManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "portable-python", "lock.json"))
	testutil.FailErr(t, "read image lock", err)
	var lock struct {
		Distributions []DistributionRecord `json:"distributions"`
	}
	testutil.FailErr(t, "decode image lock", json.Unmarshal(data, &lock))
	manifest := DefaultLaunchManifest()
	manifest.Distributions = lock.Distributions
	for i, d := range manifest.Distributions {
		manifest.Distributions[i].DistInfoPath = "packages/" + d.NormalizedName + ".dist-info"
	}
	return manifest
}

// The host leaves out what the image lacks, so a misspelt name in the pack
// would vanish without a word.
func TestPackNamesOnlyWhatTheImageShips(t *testing.T) {
	t.Parallel()
	manifest := lockedManifest(t)
	guidance := mustHelpText().guidance
	names := slices.Concat(slices.Collect(maps.Keys(guidance.Summaries)), slices.Collect(maps.Keys(guidance.Guidance)))
	for _, extra := range guidance.SummaryRemarks {
		names = append(names, extra.With)
	}
	for _, group := range guidance.Highlights {
		names = append(names, group.Distributions...)
	}
	for _, entry := range guidance.Substitutes {
		for _, offer := range entry.Alternatives {
			if offer.StdlibModule != "" && !slices.Contains(manifest.StdlibCapabilities, offer.StdlibModule) {
				t.Errorf("an alternative names %s, which the image lacks", offer.StdlibModule)
			} else if offer.Distribution != "" {
				names = append(names, offer.Distribution)
			}
		}
	}
	for _, ex := range OnDemandExamples() {
		if !exampleAvailableInManifest(manifest, ex) {
			t.Errorf("example %s names %s%s, which the image lacks", ex.ID, ex.Distribution, ex.StdlibModule)
		}
		if ex.Remark.With != "" {
			names = append(names, ex.Remark.With)
		}
	}
	for _, name := range names {
		if _, ok := manifest.FindDistribution(name); !ok {
			t.Errorf("the pack names %s, which the image lacks", name)
		}
	}
	for alias, target := range guidance.ImportAliases {
		if _, ok := manifest.FindByImport(target); !ok {
			t.Errorf("alias %s leads to %s, which the image lacks", alias, target)
		}
	}
	for _, query := range guidance.ExampleQueries {
		if _, matched := RenderPackageExamples(manifest, query); matched == 0 {
			t.Errorf("suggested query %q finds no example", query)
		}
	}
}

// A remark about another distribution is shown and found exactly while the
// image ships that distribution.
func TestRemarksFollowTheDistributionTheyAreWith(t *testing.T) {
	t.Parallel()
	shipped := lockedManifest(t)
	check := func(subject string, extra remark, page func(ImageManifest) string) {
		t.Helper()
		without := shipped
		without.Distributions = slices.DeleteFunc(slices.Clone(shipped.Distributions), func(d DistributionRecord) bool {
			return d.NormalizedName == extra.With
		})
		if !strings.Contains(page(shipped), extra.Text) || strings.Contains(page(without), extra.Text) {
			t.Errorf("the remark on %s does not follow %s", subject, extra.With)
		}
	}
	for name, extra := range mustHelpText().guidance.SummaryRemarks {
		check(name, extra, RenderPackageHelp)
	}
	for _, ex := range OnDemandExamples() {
		if ex.Remark == (remark{}) {
			continue
		}
		check(ex.ID, ex.Remark, func(m ImageManifest) string {
			text, _ := RenderPackageExamples(m, ex.Remark.Text)
			return text
		})
	}
}

// An examples document breaking any declared rule is refused at load.
func TestExamplesRefuseInvalidDeclarations(t *testing.T) {
	const valid = "{id: a, title: A, distribution: a, tasks: [t], snippet: s}"
	if _, err := parseExamples([]byte("examples: [" + valid + "]\n")); err != nil {
		t.Fatalf("valid example refused: %v", err)
	}
	for name, entries := range map[string]string{
		"unknown field":       "{id: a, title: A, distribution: a, tasks: [t], snippet: s, extra: 1}",
		"no id":               "{title: A, distribution: a, tasks: [t], snippet: s}",
		"no tasks":            "{id: a, title: A, distribution: a, snippet: s}",
		"no snippet":          "{id: a, title: A, distribution: a, tasks: [t]}",
		"no capability":       "{id: a, title: A, tasks: [t], snippet: s}",
		"two capabilities":    "{id: a, title: A, distribution: a, stdlib_module: b, tasks: [t], snippet: s}",
		"unnormalized name":   "{id: a, title: A, distribution: A_B, tasks: [t], snippet: s}",
		"remark with no name": "{id: a, title: A, distribution: a, tasks: [t], snippet: s, remark: {text: r}}",
		"repeated id":         valid + ", " + valid,
	} {
		if _, err := parseExamples([]byte("examples: [" + entries + "]\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
