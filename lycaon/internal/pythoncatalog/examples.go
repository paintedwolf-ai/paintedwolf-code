package pythoncatalog

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
)

// CapabilityExample is a usage snippet for an installed distribution or
// standard-library module, rendered only when help is asked for.
type CapabilityExample struct {
	ID           string   `yaml:"id"`
	Title        string   `yaml:"title"`
	Distribution string   `yaml:"distribution"`
	StdlibModule string   `yaml:"stdlib_module"`
	TaskPhrases  []string `yaml:"tasks"`
	Remark       remark   `yaml:"remark"`
	Snippet      string   `yaml:"snippet"`
}

func parseExamples(data []byte) ([]CapabilityExample, error) {
	var doc struct {
		Examples []CapabilityExample `yaml:"examples"`
	}
	if err := config.DecodeYAML(data, &doc); err != nil {
		return nil, fmt.Errorf("python examples: %w", err)
	}
	seen := make(map[string]struct{}, len(doc.Examples))
	for i, ex := range doc.Examples {
		if ex.ID == "" || strings.TrimSpace(ex.Title) == "" || len(ex.TaskPhrases) == 0 || strings.TrimSpace(ex.Snippet) == "" {
			return nil, fmt.Errorf("python examples: example %d (%q) needs an id, a title, tasks and a snippet", i, ex.ID)
		}
		if _, dup := seen[ex.ID]; dup {
			return nil, fmt.Errorf("python examples: id %q is repeated", ex.ID)
		}
		seen[ex.ID] = struct{}{}
		if (ex.Distribution == "") == (ex.StdlibModule == "") {
			return nil, fmt.Errorf("python examples: %q needs either a distribution or a stdlib_module", ex.ID)
		}
		if ex.Distribution != NormalizeDistributionName(ex.Distribution) {
			return nil, fmt.Errorf("python examples: %q needs a normalized distribution name", ex.ID)
		}
		if !ex.Remark.valid() {
			return nil, fmt.Errorf("python examples: the remark of %q needs a distribution and text", ex.ID)
		}
	}
	return doc.Examples, nil
}

// OnDemandExamples returns the usage examples the pack declares.
func OnDemandExamples() []CapabilityExample {
	declared := mustHelpText().examples
	out := make([]CapabilityExample, 0, len(declared))
	for _, example := range declared {
		example.TaskPhrases = slices.Clone(example.TaskPhrases)
		out = append(out, example)
	}
	return out
}

// RenderPackageExamples renders concise on-demand usage examples filtered to
// capabilities actually installed in manifest, and counts them. When query is
// non-empty, only examples matching query (by ID, distribution, stdlib module,
// title, or task phrase) are included.
func RenderPackageExamples(manifest ImageManifest, query string) (string, int) {
	q := strings.ToLower(strings.TrimSpace(query))
	var matched []CapabilityExample
	for _, ex := range OnDemandExamples() {
		if !exampleAvailableInManifest(manifest, ex) {
			continue
		}
		if q != "" && !exampleMatchesQuery(ex, ex.Remark.in(manifest), q) {
			continue
		}
		matched = append(matched, ex)
	}
	return renderExamples(manifest, matched), len(matched)
}

func renderExamples(manifest ImageManifest, examples []CapabilityExample) string {
	page := mustHelpText().guidance.Pages.Example
	var b strings.Builder
	for i, ex := range examples {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(page.render(map[string]any{
			"title":   ex.Title,
			"id":      ex.ID,
			"tasks":   strings.Join(ex.TaskPhrases, "; "),
			"remark":  ex.Remark.in(manifest),
			"snippet": ex.Snippet,
		}))
	}
	return b.String()
}

func exampleAvailableInManifest(manifest ImageManifest, ex CapabilityExample) bool {
	if ex.Distribution != "" {
		_, ok := manifest.FindDistribution(ex.Distribution)
		return ok
	}
	if ex.StdlibModule != "" {
		return slices.Contains(manifest.StdlibCapabilities, ex.StdlibModule)
	}
	return false
}

func exampleMatchesQuery(ex CapabilityExample, remarkText, q string) bool {
	if strings.Contains(strings.ToLower(ex.ID), q) ||
		strings.Contains(strings.ToLower(ex.Title), q) ||
		strings.Contains(strings.ToLower(remarkText), q) ||
		strings.Contains(strings.ToLower(ex.Distribution), q) ||
		strings.Contains(strings.ToLower(ex.StdlibModule), q) {
		return true
	}
	for _, phrase := range ex.TaskPhrases {
		if strings.Contains(strings.ToLower(phrase), q) {
			return true
		}
	}
	queryTokens := strings.Fields(q)
	if len(queryTokens) < 2 {
		return false
	}
	if tokensMatchWholeText(queryTokens, ex.Title) {
		return true
	}
	for _, phrase := range ex.TaskPhrases {
		if tokensMatchWholeText(queryTokens, phrase) {
			return true
		}
	}
	return false
}

func tokensMatchWholeText(queryTokens []string, candidate string) bool {
	fields := strings.Fields(strings.ToLower(candidate))
	tokenSet := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		tokenSet[field] = struct{}{}
		if trimmed := strings.Trim(field, ".,;:!?()[]{}\"'"); trimmed != field {
			tokenSet[trimmed] = struct{}{}
		}
	}
	for _, qt := range queryTokens {
		if _, ok := tokenSet[qt]; !ok {
			return false
		}
	}
	return true
}
