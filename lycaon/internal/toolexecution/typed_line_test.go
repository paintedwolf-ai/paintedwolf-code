package toolexecution_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

// Enter runs what the terminal holds, so that is what a person is asked about:
// once per line, with the whole line on the card, by the level that holds when
// it runs.
func TestTypedLineIsAskedAboutAsAWhole(t *testing.T) {
	t.Parallel()
	const remove = "aws s3 rb s3://old --force"
	type step struct {
		posture gate.Posture
		input   string
		cards   int
	}
	cases := map[string]struct {
		steps          []step
		command, added string
	}{
		"harmless":            {steps: []step{{gate.PostureStrict, "ls{Enter}", 0}}},
		"split":               {steps: []step{{gate.PostureStrict, "aws s", 0}, {gate.PostureStrict, "3 rb s3://old --force{Enter}", 1}}, command: remove, added: "3 rb s3://old --force"},
		"approved then Enter": {steps: []step{{gate.PostureStrict, remove, 1}, {gate.PostureStrict, "{Enter}", 0}}, command: remove},
		"approved then more":  {steps: []step{{gate.PostureStrict, remove, 1}, {gate.PostureStrict, "{Enter}ls{Enter}", 0}}, command: remove},
		"approved once":       {steps: []step{{gate.PostureStrict, remove + "{Enter}", 1}, {gate.PostureStrict, remove + "{Enter}", 1}}, command: remove},
		"interrupted":         {steps: []step{{gate.PostureStrict, remove, 1}, {gate.PostureStrict, "{Ctrl-C}ls{Enter}", 0}}, command: remove},
		"stricter level":      {steps: []step{{gate.PostureLight, remove, 0}, {gate.PostureStrict, "{Enter}", 1}}, command: remove},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			terminal := newTypedTerminal(t)
			for i, s := range c.steps {
				if got := terminal.send(t, s.posture, s.input); got != s.cards {
					t.Fatalf("step %d, %q: %d cards, want %d", i+1, s.input, got, s.cards)
				}
			}
			if c.command == "" {
				return
			}
			card := terminal.mgr.plans[len(terminal.mgr.plans)-1].Presentation
			if card.Command != c.command || card.CommandAdded != c.added {
				t.Fatalf("card shows %q with %q as new, want %q with %q", card.Command, card.CommandAdded, c.command, c.added)
			}
		})
	}
}

// A shell never runs a line the host does not know, and a person is not asked
// about it. In another program the same keys are free.
func TestUnknownLineRunsOnlyOutsideAShell(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"{Tab}", "{Up}", "{Down}", "{Left}", "{Ctrl-R}", "{Ctrl-P}", "{Ctrl-A}", "{Ctrl-Y}", "{Esc}", "{Ctrl-O}"} {
		for _, end := range []string{"{Enter}", "\n", "{Ctrl-O}"} {
			for _, program := range []bool{false, true} {
				for _, calls := range [][]string{{"ls " + key + end}, {"ls " + key, end}, {"ls ", key, end}} {
					terminal := newTypedTerminal(t)
					terminal.program = program
					testutil.FailErr(t, "set the level", terminal.store.PutProject(terminal.root, settings.ApprovalConfig{Posture: gate.PostureStrict}))
					var err error
					for _, input := range calls {
						if err = terminal.invoke(t, input); err != nil {
							break
						}
					}
					if program {
						testutil.FailErr(t, "keys in another program", err)
						continue
					}
					if !strings.Contains(fmt.Sprint(err), "TERMINAL_LINE_UNKNOWN") {
						t.Fatalf("%q in a shell: %v, want a refusal", calls, err)
					}
					if terminal.mgr.cardCount() != 0 {
						t.Fatalf("%q in a shell asked a person", calls)
					}
					testutil.FailErr(t, "a cleared line", terminal.invoke(t, "{Ctrl-C}ls{Enter}"))
				}
			}
		}
	}
}

type typedTerminal struct {
	root     string
	store    *settings.ApprovalStore
	mgr      *recordingCheckpointMgr
	executor *toolexecution.Executor
	held     hitl.HeldTyping
	program  bool
	calls    int
}

func (s *typedTerminal) Typing(string, string) hitl.HeldTyping { return s.held }
func (s *typedTerminal) ShellReads(string, string) bool        { return !s.program }

func newTypedTerminal(t *testing.T) *typedTerminal {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	effective, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve shipped packs", err)
	packs, diagnostics := extpacks.LoadEffectiveDetectionPacks(effective)
	if len(diagnostics) != 0 {
		t.Fatalf("load shipped packs: %+v", diagnostics)
	}
	catalog, err := detectionpack.LoadCatalog(detectionpack.Input{Contributed: packs})
	testutil.FailErr(t, "load detection catalog", err)
	source := detectionpack.NewGateSource(detectionpack.NewMatcher(catalog))
	approvals := settings.NewRuleApprovalGate(store, settings.Sources{
		Detections: func() settings.DetectionSource { return source },
	}).(*settings.RuleApprovalGate)

	terminal := &typedTerminal{root: t.TempDir(), store: store, mgr: &recordingCheckpointMgr{chooseRung: hitl.ApprovalRungOnce}}
	contract, ok := toolcontract.Lookup("terminal_send")
	if !ok {
		t.Fatal("terminal_send has no contract")
	}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal_send", registry.RegisterDefinition(tools.Definition{
		Contract: contract,
		Handler: func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			terminal.held = tc.Invocation.Typed.Next
			return "{}", nil
		},
		Meta: tools.ToolMeta{Name: "terminal_send", Description: "type", ArgsSchema: map[string]any{"type": "object"}},
	}))
	profiles := append(fixtureToolProfiles(t), sandbox.ToolProfile{ID: "typing", Tools: map[string]bool{"terminal_send": true}})
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), profiles)
	terminal.executor = toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "typing")
	terminal.executor.Approvals.SetCheckpointManager(t.Context(), terminal.mgr, approvals)
	terminal.executor.Boundary.SetTypingTerminals(terminal)
	return terminal
}

// send types input and returns how many cards it raised.
func (s *typedTerminal) send(t *testing.T, posture gate.Posture, input string) int {
	t.Helper()
	testutil.FailErr(t, "set the level", s.store.PutProject(s.root, settings.ApprovalConfig{Posture: posture}))
	before := s.mgr.cardCount()
	testutil.FailErr(t, "terminal_send", s.invoke(t, input))
	return s.mgr.cardCount() - before
}

func (s *typedTerminal) invoke(t *testing.T, input string) error {
	t.Helper()
	s.calls++
	_, err := s.executor.Invoke(t.Context(), "terminal_send", map[string]any{"id": "t1", "input": input}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session", ProjectID: "project", ToolCallID: fmt.Sprintf("call-%d", s.calls), Agent: "typing"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "root", Path: s.root, IsPrimary: true}}, ActiveRootID: "root",
		},
	})
	return err
}
