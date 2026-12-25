package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/densource"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
)

// failureModes is one family's self-test: a clean tree, a seeded violation,
// a renamed anchor, a stale exemption, an empty selection and an unreadable
// or unparsable source.
type failureModes struct {
	rule                   invariants.Invariant
	clean, seeded, renamed map[string]string
	empty                  func(t *testing.T) *invariants.Corpus
	unreadable             invariants.Invariant
	unreadableFiles        map[string]string
}

func (m failureModes) run(t *testing.T) {
	t.Helper()
	stale := m.rule
	stale.Exempt = append(append([]invariants.Exemption(nil), m.rule.Exempt...), invariants.Exemption{Key: "no-such-key", Reason: "fixture"})
	for name, tc := range map[string]struct {
		rule   invariants.Invariant
		corpus func(t *testing.T) *invariants.Corpus
		want   invariantstest.Outcome
	}{
		"clean":            {rule: m.rule, corpus: tree(m.clean), want: invariantstest.Passes},
		"seeded violation": {rule: m.rule, corpus: tree(m.seeded), want: invariantstest.Violates},
		"renamed anchor":   {rule: m.rule, corpus: tree(m.renamed), want: invariantstest.MissesAnchor},
		"stale exemption":  {rule: stale, corpus: tree(m.clean), want: invariantstest.StaleExemption},
		"empty corpus":     {rule: m.rule, corpus: m.empty, want: invariantstest.Fails},
		"unreadable file":  {rule: m.unreadable, corpus: tree(m.unreadableFiles), want: invariantstest.Fails},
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

const vendorDir = "lycaon/config/runtime/scanners/rules/vendor"

func TestVendorPinFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{vendorDir + "/x/rules/rule.yaml": "rules: []\n"}
	failureModes{
		rule:  invariantstest.Rule(t, vendorpin.Family, "scan-rule-trees-hold-only-regular-files"),
		clean: clean,
		// A nested .git turns the catalog into a submodule pointer.
		seeded:  invariantstest.With(clean, map[string]string{vendorDir + "/x/.git/HEAD": "ref: refs/heads/main\n"}),
		renamed: map[string]string{"lycaon/config/runtime/scanners/rules/vendored/x/rule.yaml": "rules: []\n"},
		empty: func(t *testing.T) *invariants.Corpus {
			corpus := invariantstest.Fixture(t, map[string]string{"lycaon/config/runtime/scanners/rules/README.md": "rules\n"})
			contractcheck.FailErr(t, "create the vendor directory", os.MkdirAll(filepath.Join(corpus.Root(), filepath.FromSlash(vendorDir)), 0o755))
			return corpus
		},
		// A tree git cannot read invariantstest.Fails the tracked-files rule.
		unreadable:      invariantstest.Rule(t, vendorpin.Family, "scan-rule-files-are-tracked"),
		unreadableFiles: clean,
	}.run(t)
}

const diagnostics = "lycaon/internal/extpacks/diagnostics.go"

func diagnosticsSource(severity string) string {
	return "package extpacks\n\nconst (\n\tDiagA = \"a\"\n\tDiagB = \"b\"\n)\n\n" +
		"var allDiagnosticCodes = []string{DiagA, DiagB}\n\n" +
		"var " + severity + " = map[string]string{DiagA: \"error\", DiagB: \"warning\"}\n"
}

func TestEnumClosureFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{diagnostics: diagnosticsSource("diagnosticSeverity")}
	extension := invariantstest.Rule(t, enumclosure.Family, "extension-diagnostics-are-registered-and-graded")
	failureModes{
		rule:  extension,
		clean: clean,
		seeded: map[string]string{diagnostics: "package extpacks\n\nconst (\n\tDiagA = \"a\"\n\tDiagB = \"b\"\n)\n\n" +
			"var allDiagnosticCodes = []string{DiagA, DiagB}\n\nvar diagnosticSeverity = map[string]string{DiagA: \"error\"}\n"},
		renamed: map[string]string{diagnostics: diagnosticsSource("severityOf")},
		// No Diag constants: the selection is empty.
		empty: tree(map[string]string{diagnostics: "package extpacks\n\nconst CodeA = \"a\"\n\n" +
			"var allDiagnosticCodes = []string{CodeA}\n\nvar diagnosticSeverity = map[string]string{CodeA: \"error\"}\n"}),
		unreadable:      extension,
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/extpacks/broken.go": "package extpacks\n\nfunc broken( {\n"}),
	}.run(t)
}

const navModel = "lycaon-den/src/settings/settings-nav-model.ts"

var navSections = `const sections = [
  { label: "General" }, { label: "Advanced" }, { label: "Approvals" }, { label: "Providers" },
  { label: "Models" }, { label: "Cost" }, { label: "Security scanners" }, { label: "Extensions" },
  { label: "Projects" }, { label: "Shortcuts" },
];
`

func TestDenSourceFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		navModel:                            navSections,
		"docs/guide.md":                     "Open Settings → General → Display.\n",
		"lycaon/config/packs/p/guidance.md": "See Settings → Cost.\n",
	}
	pointers := invariantstest.Rule(t, densource.Family, "settings-pointers-name-real-sections")
	failureModes{
		rule:    pointers,
		clean:   clean,
		seeded:  invariantstest.With(clean, map[string]string{"docs/guide.md": "Open Settings → Nowhere to look.\n"}),
		renamed: invariantstest.With(clean, map[string]string{navModel: "", "lycaon-den/src/settings/nav.ts": navSections}),
		// No copy under the stock packs: the selection is empty.
		empty: tree(map[string]string{navModel: navSections, "docs/guide.md": "Open Settings → Cost.\n"}),
		// A navigation model that parses to too few labels ends the check.
		unreadable:      pointers,
		unreadableFiles: invariantstest.With(clean, map[string]string{navModel: `{ label: "General" }`}),
	}.run(t)
}

const debugPaths = "lycaon/internal/debugpaths/debugpaths.go"

func TestClosureFailsClosed(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		debugPaths:                 "package debugpaths\n\nfunc Files() {}\n",
		"scripts/debug-session.sh": "#!/bin/sh\necho capturing\n",
		"scripts/debug-capture.sh": "#!/bin/sh\necho done\n",
	}
	scripts := invariantstest.Rule(t, closure.Family, "capture-scripts-name-only-catalog-files")
	failureModes{
		rule:       scripts,
		clean:      clean,
		seeded:     invariantstest.With(clean, map[string]string{"scripts/debug-capture.sh": "#!/bin/sh\necho > bogus-capture.jsonl\n"}),
		renamed:    invariantstest.With(clean, map[string]string{debugPaths: "package debugpaths\n\nfunc Catalog() {}\n"}),
		empty:      tree(invariantstest.With(clean, map[string]string{"scripts/debug-capture.sh": ""})),
		unreadable: scripts,
		unreadableFiles: invariantstest.With(clean, map[string]string{
			"lycaon/internal/debugpaths/broken.go": "package debugpaths\n\nfunc broken( {\n",
		}),
	}.run(t)
}

const commandPlan = "lycaon/internal/commandsurface/plan.go"

// The plan's types decide which fields a walk has to enter: directly, behind
// a node interface, or through a type of its own.
func TestPlanWalksEnterWhateverHoldsACommand(t *testing.T) {
	t.Parallel()
	const types = `package commandsurface

type Statement struct {
	Command CommandNode
	Line    int
}
type CommandNode interface{ commandNode() }
type Simple struct {
	Name  string
	Words []Word
}
type Test struct{ Operand *Word }
type Named struct{ Name string }
type Word struct{ Parts []Part }
type Part interface{ part() }
type Substitution struct{ Statements []Statement }

func (Simple) commandNode()  {}
func (Test) commandNode()    {}
func (Named) commandNode()   {}
func (Substitution) part()   {}
`
	const clone = `
func cloneStatements(list []Statement) { WalkPlan(list) }
`
	const walk = `
func WalkPlan(list []Statement) {
	for _, s := range list {
		switch c := s.Command.(type) {
		case Simple:
			words(c.Words)
		case Test:
			words([]Word{*c.Operand})
		}
	}
}
func words(list []Word) {
	for _, w := range list {
		for _, p := range w.Parts {
			WalkPlan(p.(Substitution).Statements)
		}
	}
}
`
	rule := invariantstest.Rule(t, closure.Family, "plan-walks-enter-whatever-holds-a-command")
	for name, tc := range map[string]struct {
		source string
		want   invariantstest.Outcome
		sites  int
	}{
		"every holder entered":       {types + clone + walk, invariantstest.Passes, 0},
		"a kind left out":            {types + clone + strings.Replace(walk, "words([]Word{*c.Operand})", "", 1), invariantstest.Violates, 2},
		"a new field of a kind":      {strings.Replace(types, "Name  string\n", "Name  string\n\tArray []Word\n", 1) + clone + walk, invariantstest.Violates, 2},
		"a copy that shares a field": {types + "\nfunc cloneStatements(list []Statement) { _ = list[0].Command }\n" + walk, invariantstest.Violates, 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, map[string]string{commandPlan: tc.source}), rule), tc.want, tc.sites)
		})
	}
}

const promptsDir = "lycaon/internal/prompts/"

var readerFactsTree = map[string]string{
	promptsDir + "reader.go": "package prompts\n\ntype Reader struct{ facts map[string]any }\n\n" +
		"func (r Reader) Facts() map[string]any { return r.facts }\n\n" +
		"type ReaderPublisher struct{}\n\nfunc (p *ReaderPublisher) Project() map[string]any { return map[string]any{\"root\": \"@a\"} }\n",
	promptsDir + "reader_facts.go":       "package prompts\n\nfunc buildReaderFacts() map[string]any { return (&ReaderPublisher{}).Project() }\n",
	promptsDir + "reader_facts_vocab.go": "package prompts\n\nfunc Vars(r Reader, occurrence map[string]any) (map[string]any, error) {\n\tout := r.Facts()\n\tfor k, v := range occurrence {\n\t\tout[k] = v\n\t}\n\treturn out, nil\n}\n",
}

// Reader facts reach templates only through Vars, the one site that may read
// them raw.
func TestPromptVarsThroughVarsFailsClosed(t *testing.T) {
	t.Parallel()
	failureModes{
		rule:  invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "prompt-vars-through-vars")),
		clean: readerFactsTree,
		seeded: invariantstest.With(readerFactsTree, map[string]string{
			"lycaon/internal/kick/render.go": "package kick\n\nimport \"github.com/lycaon/lycaon/internal/prompts\"\n\nfunc render(r prompts.Reader) map[string]any { return r.Facts() }\n",
		}),
		renamed: invariantstest.With(readerFactsTree, map[string]string{
			promptsDir + "reader_facts_vocab.go": strings.ReplaceAll(readerFactsTree[promptsDir+"reader_facts_vocab.go"], "func Vars(", "func Variables("),
		}),
		empty:           tree(nil),
		unreadable:      invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "prompt-vars-through-vars")),
		unreadableFiles: invariantstest.With(readerFactsTree, map[string]string{promptsDir + "broken.go": "package prompts\n\nfunc broken( {\n"}),
	}.run(t)
}
