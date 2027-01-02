package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const debugPaths = "lycaon/internal/debugpaths/debugpaths.go"

func TestExtensionDiagnosticsAreGraded(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"extension-diagnostics-are-registered-and-graded", "internal/extpacks/diagnostics.go",
		"package extpacks\n\nconst (\n\tDiagA = \"a\"\n\tDiagB = \"b\"\n)\n\nvar allDiagnosticCodes = []string{DiagA, DiagB}\n\nvar diagnosticSeverity = map[string]string{DiagA: \"error\"$}\n",
		"", ", DiagB: \"warning\"", 5, nil,
	}
	tc.checkID(t, enumclosure.Family, invariants.ID{Call: "diagnostics_diagnosticseverity", Finding: "only_in_declared", Key: "DiagB"})
}

// Reader facts reach templates only through Vars.
func TestPromptVarsComeFromVars(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"prompt-vars-through-vars", "internal/kick/render.go",
		"package kick\n\nimport \"github.com/lycaon/lycaon/internal/prompts\"\n\nfunc render(r prompts.Reader) map[string]any { return $ }\n",
		"r.Facts()", "prompts.Vars(r, nil)", 5, map[string]string{
			"lycaon/internal/prompts/reader.go":             "package prompts\n\ntype Reader struct{ facts map[string]any }\n\nfunc (r Reader) Facts() map[string]any { return r.facts }\n\ntype ReaderPublisher struct{}\n\nfunc (p *ReaderPublisher) Project() map[string]any { return nil }\n",
			"lycaon/internal/prompts/reader_facts.go":       "package prompts\n\nfunc buildReaderFacts() map[string]any { return (&ReaderPublisher{}).Project() }\n",
			"lycaon/internal/prompts/reader_facts_vocab.go": "package prompts\n\nfunc Vars(r Reader, occurrence map[string]any) map[string]any { return r.Facts() }\n",
		},
	}
	tc.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":render:Reader.Facts")
}

// Code moved to another package leaves every form of its old path behind in
// the rules that compare with it.
func TestRulesNameMovedPaths(t *testing.T) {
	t.Parallel()
	const file = "test/contract/invariants/sample/rule.go"
	support := map[string]string{"lycaon/internal/kept/kept.go": "package kept\n\ntype Record struct{}\n"}
	for name, tc := range map[string]struct{ source, bad, good, key string }{
		"directory":           {"var _ = inside(\"$\")", "internal/moved", "internal/kept", "internal/moved"},
		"import path":         {"var _ = from(\"$\")", "github.com/lycaon/lycaon/internal/moved", "github.com/lycaon/lycaon/internal/kept", "internal/moved"},
		"joined constant":     {"const root = \"github.com/lycaon/lycaon/internal/\"\n\nvar _ = from(root + \"$\")", "moved", "kept", "internal/moved"},
		"file in site key":    {"var _ = at(\"$:run\")", "internal/kept/moved.go", "internal/kept/kept.go", "internal/kept/moved.go"},
		"package symbol":      {"var _ = at(\"$\")", "internal/moved.Record", "internal/kept.Record", "internal/moved.Record"},
		"pattern":             {"var _ = matching(\"$\")", "internal/moved/*.go", "internal/kept/*.go", "internal/moved/*.go"},
		"directory of a verb": {"var _ = format(\"$/%s.go\")", "internal/moved", "internal/kept", "internal/moved"},
		"top folder":          {"var _ = from(\"$\")", "github.com/lycaon/lycaon/moved/area", "github.com/lycaon/lycaon/internal/kept", "moved/area"},
		"joined parts":        {"var _ = filepath.Join(root(), \"internal\", \"$\")", "moved", "kept", "internal/moved"},
		"beside a parameter":  {"const dir = \"internal/kept/\"\n\nfunc in(dir string) string { return dir + \"moved.go\" }\n\nvar _ = in(\"$\")", "internal/moved", "internal/kept", "internal/moved"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			line := 3 + strings.Count(tc.source, "\n")
			argumentCase{
				"rules-name-paths-that-exist", file, "package sample\n\n" + tc.source + "\n",
				tc.bad, tc.good, line, support,
			}.checkKey(t, closure.Family, tc.key)
		})
	}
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
		source   string
		sites    int
		key, row string
	}{
		"every holder entered":       {source: types + clone + walk},
		"a kind left out":            {types + clone + strings.Replace(walk, "words([]Word{*c.Operand})", "", 1), 2, "WalkPlan:Test.Operand", "Operand *Word"},
		"a new field of a kind":      {strings.Replace(types, "Name  string\n", "Name  string\n\tArray []Word\n", 1) + clone + walk, 2, "WalkPlan:Simple.Array", "Array []Word"},
		"a copy that shares a field": {types + "\nfunc cloneStatements(list []Statement) { _ = list[0].Command }\n" + walk, 4, "cloneStatements:Word.Parts", "Parts []Part"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			expectPlanSites(t, rule, tc.source, tc.sites, tc.key, tc.row)
		})
	}
}

// A field that no form reaches is reported, whichever type it is on.
func TestReferenceFormsCoverTheGrammar(t *testing.T) {
	t.Parallel()
	const types = `package commandsurface

type Statement struct{ Command CommandNode }
type CommandNode interface{ commandNode() }
type SimpleCommand struct{ Words []DeferredWord }
type DeferredWord struct{ Parts []WordNode }
type WordNode interface{ wordNode() }
type ParameterPart struct {
	Name     string
	Argument *DeferredWord
}

func (SimpleCommand) commandNode() {}
func (ParameterPart) wordNode()    {}
`
	rule := invariantstest.Rule(t, closure.Family, "reference-forms-cover-the-grammar")
	for name, tc := range map[string]struct {
		source   string
		sites    int
		key, row string
	}{
		"places the forms reach": {source: types},
		"a new place":            {strings.Replace(types, "Argument *DeferredWord", "Argument, Default *DeferredWord", 1), 1, "ParameterPart.Default", "Default *DeferredWord"},
		"a new kind":             {types + "\ntype Loop struct{ Until []Statement }\n\nfunc (Loop) commandNode() {}\n", 1, "Loop.Until", "Until []Statement"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			expectPlanSites(t, rule, tc.source, tc.sites, tc.key, tc.row)
		})
	}
}

// expectPlanSites checks a rule against one version of the plan's types: how
// many fields it reports, and that one of them is the field declared at row.
func expectPlanSites(t *testing.T, rule invariants.Invariant, source string, sites int, key, row string) {
	t.Helper()
	result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{commandPlan: source}), rule)
	if sites == 0 {
		invariantstest.Expect(t, result, invariantstest.Passes, 0)
		return
	}
	invariantstest.Expect(t, result, invariantstest.Violates, sites)
	before, _, _ := strings.Cut(source, row)
	line := strings.Count(before, "\n") + 1
	col := len(before) - strings.LastIndex(before, "\n")
	invariantstest.ExpectSite(t, result.Violations, commandPlan, line, col, invariants.ID{Call: "check", Finding: "violation", Key: key})
}

func TestWorkerFactsHaveOneReader(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, closure.Family, "worker-facts-have-one-reader")
	base := map[string]string{
		"lycaon/internal/workerstate/state.go": "package workerstate\ntype Facts struct{}\n",
		"lycaon/internal/session/workeroutcomes/state.go": `package workeroutcomes
import state "github.com/lycaon/lycaon/internal/workerstate"
type StateReader struct{}
func (StateReader) Observe() state.Facts { return state.Facts{} }
`,
		"lycaon/internal/wait/other.go": "package wait\ntype Facts struct{}\nvar _ = Facts{}\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)
	const path = "internal/wait/alias.go"
	files := invariantstest.With(base, map[string]string{"lycaon/" + path: `package wait
import state "github.com/lycaon/lycaon/internal/workerstate"
type Copy = state.Facts
var _ = []Copy{{}}
`})
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+path, 4, 16, invariants.ID{Call: "check", Finding: "violation", Key: path + ":<package>"})
}

func TestUnsettledWorkerWakesReachWaits(t *testing.T) {
	rule := invariantstest.Rule(t, closure.Family, "unsettled-worker-wakes-reach-waits")
	const file = "internal/coordinator/loopwake/nudge.go"
	for _, effects := range []string{"[breaks_sleep, running_worker]", "[running_worker]", "[breaks_sleep]", "[]"} {
		t.Run(effects, func(t *testing.T) {
			files := map[string]string{
				"lycaon/" + file: `package loopwake
type Nudges struct{}
func (*Nudges) Nudge(ctx, session, wake, inform, job, env string) {}
func send(n *Nudges) {
	const notice = "worker.new.notice"
	n.Nudge("", "", notice, "", "job", "")
	n.Nudge("", "", "process.finished", "", "command", "")
}
`,
				"lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml": "anchors:\n  - id: worker.new.notice\n    loop_wake: " + effects + "\n",
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			if effects == "[breaks_sleep, running_worker]" {
				invariantstest.Expect(t, result, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 6, 18, invariants.ID{Call: "check", Finding: "violation", Key: file + ":send"})
		})
	}
}

const (
	toolContractSource = "lycaon/internal/toolcontract/contract.go"
	toolTableSource    = "lycaon/internal/toolcontract/contracts.generated.go"
	operationManifest  = "lycaon/config/packs/painted-wolf/platform/tools/native-operations.yaml"
)

const everyContractFact = `Owner: "o", Reversibility: ReversibilityRecoverable, Batch: BatchShared, ` +
	`BatchConcurrencyLimit: 2, Lifecycle: LifecycleReadOnly, AskAllowed: true, Capabilities: CapabilitySocket, ` +
	`FileChangeWhenArg: "dest", ChunkablePayload: true, SurveyNeutral: true, SessionScope: SessionScopeAddressed, ` +
	`SocketArg: "s", BoundedInProcess: true, SecretReferenceSurface: SecretSurfaceFile, ` +
	`SecretReferenceArgs: []string{"c"}, KeystrokeArg: "k", DisplayOnlyArgs: []string{"d"}`

func toolContractTree() map[string]string {
	return map[string]string{
		toolContractSource: `package toolcontract

type (
	Reversibility int
	BatchPolicy   int
	Lifecycle     int
	Capability    uint64
	SessionScope  string
	SecretSurface string
	Class         uint64
)

const (
	ReversibilityRecoverable Reversibility = 0
	BatchShared              BatchPolicy   = 1
	LifecycleReadOnly        Lifecycle     = 0
	CapabilitySocket         Capability    = 1
	SessionScopeAny          SessionScope  = ""
	SessionScopeAddressed    SessionScope  = "addressed"
	SecretSurfaceFile        SecretSurface = "file"
	SecretSurfaceMCP         SecretSurface = "mcp"
	ClassPollsWork           Class         = 1
	ClassProcessControl      Class         = 2
)

type Contract struct {
	Owner                  string
	Reversibility          Reversibility
	Batch                  BatchPolicy
	BatchConcurrencyLimit  int
	Lifecycle              Lifecycle
	AskAllowed             bool
	Capabilities           Capability
	FileChangeWhenArg      string
	ChunkablePayload       bool
	SurveyNeutral          bool
	SessionScope           SessionScope
	SocketArg              string
	BoundedInProcess       bool
	SecretReferenceSurface SecretSurface
	SecretReferenceArgs    []string
	KeystrokeArg           string
	DisplayOnlyArgs        []string
}
`,
		toolTableSource: `package toolcontract

var compiledContracts = map[string]Contract{
	"wait":   {` + everyContractFact + `},
	"signal": {Owner: "o", Capabilities: 0},
}

var compiledClassMembers = map[Class][]string{
	ClassPollsWork:      {"wait"},
	ClassProcessControl: {"signal"},
}
`,
		operationManifest: "operations:\n  processes: [signal]\n",
	}
}

func TestToolContractFactsFailClosed(t *testing.T) {
	t.Parallel()
	clean := toolContractTree()
	edit := func(file, from, to string) map[string]string {
		return invariantstest.With(clean, map[string]string{file: strings.Replace(clean[file], from, to, 1)})
	}
	rule := invariantstest.Rule(t, closure.Family, "tool-contract-facts-have-members")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, clean), rule), invariantstest.Passes, 0)
	for name, files := range map[string]map[string]string{
		"an unset field":                        edit(toolTableSource, "SurveyNeutral: true, ", ""),
		"a flag that only an operation carries": edit(toolTableSource, `KeystrokeArg: "k", `, ""),
		"a value without a member":              edit(toolContractSource, "LifecycleReadOnly        Lifecycle     = 0", "LifecycleReadOnly        Lifecycle     = 0\n\tLifecycleGone Lifecycle = 1"),
		"a class that holds only operations":    edit(toolTableSource, `{"wait"}`, `{"signal"}`),
		"a field without a reader":              edit(toolContractSource, "SurveyNeutral          bool", "SurveyNeutral          bool\n\tHeld bool"),
	} {
		if name == "a flag that only an operation carries" {
			files[toolTableSource] = strings.Replace(files[toolTableSource], `Capabilities: 0}`, `Capabilities: 0, KeystrokeArg: "k"}`, 1)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 1)
		})
	}
}

func TestToolReachFailsClosed(t *testing.T) {
	t.Parallel()
	const reader = "lycaon/internal/kick/kick.go"
	asks := func(tool string) string {
		return "package kick\n\nimport \"github.com/lycaon/lycaon/internal/toolreach\"\n\nfunc ask(r toolreach.Request) bool { return r.Status(\"" + tool + "\") == 1 }\n"
	}
	clean := invariantstest.With(toolContractTree(), map[string]string{
		"lycaon/internal/toolreach/reach.go": "package toolreach\n\ntype Request struct{}\n\nfunc (r Request) Status(tool string) int { return 0 }\n",
		reader:                               asks("wait"),
	})
	rule := invariantstest.Rule(t, closure.Family, "tool-reach-is-asked-about-catalog-tools")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, clean), rule), invariantstest.Passes, 0)
	seeded := invariantstest.With(clean, map[string]string{reader: asks("signal")})
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, seeded), rule), invariantstest.Violates, 1)
}
