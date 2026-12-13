package providerboundary_test

import (
	"os"
	"path/filepath"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/providerboundary"
)

type failureModes struct {
	rule                   invariants.Invariant
	clean, seeded, renamed map[string]string
	empty                  func(t *testing.T) *invariants.Corpus
	unreadableFiles        map[string]string
}

func (m failureModes) run(t *testing.T) {
	t.Helper()
	stale := m.rule
	stale.Exempt = append(append([]invariants.Exemption(nil), m.rule.Exempt...), invariants.Exemption{
		Key:    "no-such-exemption-key",
		Reason: "fixture stale exemption check",
	})
	for name, tc := range map[string]struct {
		rule   invariants.Invariant
		corpus func(t *testing.T) *invariants.Corpus
		want   invariantstest.Outcome
	}{
		"clean":            {rule: m.rule, corpus: tree(m.clean), want: invariantstest.Passes},
		"seeded violation": {rule: m.rule, corpus: tree(m.seeded), want: invariantstest.Violates},
		"renamed anchor":   {rule: m.rule, corpus: tree(m.renamed), want: invariantstest.MissesAnchor},
		"stale exemption":  {rule: stale, corpus: tree(m.clean), want: invariantstest.StaleExemption},
		"empty selection":  {rule: m.rule, corpus: m.empty, want: invariantstest.Fails},
		"unreadable file":  {rule: m.rule, corpus: tree(m.unreadableFiles), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(tc.corpus(t), tc.rule), tc.want, 0)
		})
	}
}

func tree(files map[string]string) func(t *testing.T) *invariants.Corpus {
	return func(t *testing.T) *invariants.Corpus { return invariantstest.Fixture(t, files) }
}

func TestGoIdentityRuleFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		"lycaon/internal/llm/types.go": `package llm

type CatalogEntry struct {
	ID    string
	Kind  string
	Model string
}

func (e CatalogEntry) ProviderID() string { return e.ID }
func (e CatalogEntry) KindName() string   { return e.Kind }

func IsConfigured(e CatalogEntry) bool {
	return e.Model != "" && e.ProviderID() != ""
}
`,
		"lycaon/internal/llm/providers/sample/adapter.go": `package sample

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
)

func NeedsQuirk(e llm.CatalogEntry) bool {
	return e.Kind == "anthropic" || strings.HasPrefix(e.Model, "claude-")
}
`,
		"lycaon/internal/other/events.go": `package other

type Event struct {
	Kind string
}

type OutputProtocolKind string

type ProviderOutputProtocolError struct {
	Kind OutputProtocolKind
}

func IsUser(e Event, pe *ProviderOutputProtocolError) bool {
	return e.Kind == "user" || (pe != nil && pe.Kind == "malformed_envelope")
}
`,
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, providerboundary.Family, "model-and-provider-identity-stays-in-adapters"))
	failureModes{
		rule:  rule,
		clean: clean,
		seeded: invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/branch.go": `package llm

import "strings"

func IsSpecial(e CatalogEntry) bool {
	m := strings.ToLower(e.Model)
	return m == "claude-3"
}
`,
		}),
		renamed: map[string]string{
			"lycaon/internal/models/types.go": "package models\n\ntype Entry struct{ Model string }\n",
		},
		empty: tree(map[string]string{
			"lycaon/internal/llm/types.go": "package llm\n",
		}),
		unreadableFiles: invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/broken.go": "package llm\n\nfunc broken( {\n",
		}),
	}.run(t)

	// Exercise switch, strings.* match, map literal index, method call, parameter taint, and provider Kind.
	t.Run("detects all comparison shapes", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/shapes.go": `package llm

import "strings"

const anthropicKind = "anthropic"

func checkShapes(e CatalogEntry, modelID string) bool {
	var pid = e.ProviderID()
	if "openai" == e.Kind {
		return true
	}
	switch strings.TrimSpace(e.Kind) {
	case anthropicKind:
		return true
	}
	if strings.Contains(modelID, "gpt") || strings.EqualFold("claude", pid) {
		return true
	}
	table := map[string]bool{"gemini": true}
	return table[e.Kind]
}
`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 5)
	})

	t.Run("honors site exemption", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/matcher.go": `package llm

import "strings"

func MatchModel(modelID, prefix string) bool {
	return strings.HasPrefix(modelID, prefix)
}
`,
		})
		exempted := rule
		exempted.Exempt = []invariants.Exemption{
			{Key: "internal/llm/matcher.go:MatchModel", Reason: "model catalog matcher"},
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), exempted), invariantstest.Passes, 0)
	})
}

func TestAdapterWritesRuleFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		"lycaon/internal/llm/result.go": `package llm

type TurnOutcome struct {
	Text      string
	ModelTier string
	IsLocal   bool
	ByteSize  int
}
`,
		"lycaon/internal/coordinator/promptloop/loop.go": `package promptloop

import "github.com/lycaon/lycaon/internal/llm"

func ReadOutcome(o *llm.TurnOutcome) string {
	return o.Text
}
`,
		"lycaon/internal/llm/providers/sample/adapter.go": `package sample

import "github.com/lycaon/lycaon/internal/llm"

type internalMeta struct {
	ModelTier string
	Family    string
}

func Run() *llm.TurnOutcome {
	_ = internalMeta{ModelTier: "small", Family: "test"}
	return &llm.TurnOutcome{Text: "ok", ByteSize: 2}
}
`,
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, providerboundary.Family, "adapter-fields-stay-out-of-loop-structs"))
	failureModes{
		rule:  rule,
		clean: clean,
		seeded: invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/providers/sample/adapter.go": `package sample

import "github.com/lycaon/lycaon/internal/llm"

func Run() *llm.TurnOutcome {
	out := &llm.TurnOutcome{ModelTier: "small"}
	out.IsLocal = true
	return out
}
`,
		}),
		renamed: map[string]string{
			"lycaon/internal/llm/result.go":                   clean["lycaon/internal/llm/result.go"],
			"lycaon/internal/llm/providers/sample/adapter.go": clean["lycaon/internal/llm/providers/sample/adapter.go"],
		},
		empty: func(t *testing.T) *invariants.Corpus {
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/coordinator/promptloop/loop.go": "package promptloop\n\nfunc Run() {}\n",
			})
			contractcheck.FailErr(t, "create empty providers dir", os.MkdirAll(filepath.Join(corpus.Root(), "lycaon/internal/llm/providers"), 0o755))
			return corpus
		},
		unreadableFiles: invariantstest.With(clean, map[string]string{
			"lycaon/internal/llm/providers/sample/broken.go": "package sample\n\nfunc broken( {\n",
		}),
	}.run(t)
}

func TestYAMLAndTemplatesRuleFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		"lycaon/config/packs/painted-wolf/platform/policy/RULE.yaml": `id: RULE
when: paintedwolf.rejection_code == "RULE"
message: '{% if provider_id %}From {{ provider_id }}{% else %}From provider{% endif %}'
`,
		"lycaon/config/packs/painted-wolf/platform/guidance/notice.md": `{% if model %}Model {{ model }} reported an error.{% endif %}
`,
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, providerboundary.Family, "rules-and-templates-do-not-branch-on-model-or-provider"))
	failureModes{
		rule:  rule,
		clean: clean,
		seeded: invariantstest.With(clean, map[string]string{
			"lycaon/config/packs/painted-wolf/platform/policy/BAD.yaml": `id: BAD
when: paintedwolf.model_tier == "small"
message: '{% if provider_id == "anthropic" %}special{% endif %}'
`,
		}),
		renamed: map[string]string{
			"lycaon/config/other/policy/RULE.yaml": clean["lycaon/config/packs/painted-wolf/platform/policy/RULE.yaml"],
		},
		empty: func(t *testing.T) *invariants.Corpus {
			corpus := invariantstest.Fixture(t, nil)
			contractcheck.FailErr(t, "create empty packs dir", os.MkdirAll(filepath.Join(corpus.Root(), "lycaon/config/packs"), 0o755))
			return corpus
		},
		unreadableFiles: invariantstest.With(clean, map[string]string{
			"lycaon/config/packs/painted-wolf/platform/policy/BROKEN.yaml": "when: [unclosed\n",
		}),
	}.run(t)

	t.Run("detects structured when and go template branches", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(clean, map[string]string{
			"lycaon/config/packs/painted-wolf/platform/workflows/w.yaml": `steps:
  - when:
      provider_kind: anthropic
`,
			"lycaon/config/packs/painted-wolf/platform/guidance/g.tmpl": `{{ if eq .model "gpt-4" }}special{{ end }}`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 2)
	})
}

func TestDenProviderKindRuleFailsClosed(t *testing.T) {
	t.Parallel()
	const providersYAML = "lycaon/config/packs/painted-wolf/platform/host/providers.yaml"
	clean := map[string]string{
		providersYAML: `providers:
  - id: openai
    kind: openai
  - id: anthropic
    kind: anthropic
`,
		"lycaon/internal/llm/provider_helpers.go": `package llm

var providerKindSpecs = map[string]struct{}{
	"nativegen": {},
}
`,
		"lycaon-den/src/api/provider-kinds.generated.ts": `export const PROVIDER_KINDS = ["openai", "anthropic", "nativegen"] as const;`,
		"lycaon-den/src/settings/providers.ts": `// Comments mentioning "openai" or 'anthropic' are ignored.
/* Block comment mentioning "nativegen" is ignored. */
export const label = "Provider settings";
`,
		"lycaon-den/src/settings/providers.test.ts": `export const fixtureKind = "openai";`,
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, providerboundary.Family, "den-names-no-provider-kind-literal"))
	failureModes{
		rule:  rule,
		clean: clean,
		seeded: invariantstest.With(clean, map[string]string{
			"lycaon-den/src/settings/providers.ts": `export function isAnthropic(kind: string): boolean { return kind === "anthropic"; }`,
		}),
		renamed: invariantstest.With(clean, map[string]string{
			providersYAML: "",
			"lycaon/config/packs/painted-wolf/platform/host/renamed.yaml": clean[providersYAML],
		}),
		empty: func(t *testing.T) *invariants.Corpus {
			corpus := invariantstest.Fixture(t, map[string]string{
				providersYAML: clean[providersYAML],
			})
			contractcheck.FailErr(t, "create empty den src dir", os.MkdirAll(filepath.Join(corpus.Root(), "lycaon-den/src"), 0o755))
			return corpus
		},
		unreadableFiles: invariantstest.With(clean, map[string]string{
			providersYAML: "providers: [unclosed\n",
		}),
	}.run(t)

	t.Run("reads provider-kinds.yaml when present", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(clean, map[string]string{
			"lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml": "kinds:\n  cloudflare-workers-ai:\n    protocol: openai-compatible\n",
			"lycaon-den/src/settings/providers.ts":                               `export const isCF = (k: string) => k === 'cloudflare-workers-ai';`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
	})
}
