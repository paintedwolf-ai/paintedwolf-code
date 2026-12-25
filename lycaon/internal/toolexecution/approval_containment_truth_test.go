package toolexecution_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// Authorization can cover a capability without changing what the process can do.
// Observe the real executor's gate inputs and claim the real launch permit; the
// collaborator allows review so this isolates factual projection, not matching.
type containmentObservingGate struct {
	countingApprovalGate
	actions []hitl.ProposedAction
}

func (g *containmentObservingGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.actions = append(g.actions, action)
	return &hitl.ApprovalResult{}, nil
}

func TestReviewedHostExecutionPreservesPhysicalBoundaryFacts(t *testing.T) {
	root := t.TempDir()
	approvals := &containmentObservingGate{}
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	entered := false
	testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		req, reject := tools.ConfineRequestForSpawn(ctx, tc, nil)
		if reject != nil {
			return "", reject
		}
		if !req.HostExecution {
			t.Error("approved host execution lost its launch capability")
		}
		entered = true
		return "done", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 4)}, approvals)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
	}
	_, err := executor.Invoke(t.Context(), "command", map[string]any{"command": "printf fixture", "capability_request": map[string]any{"host_execution": true}}, tc)
	testutil.FailErr(t, "invoke authorized host execution", err)
	if !entered || len(approvals.actions) == 0 {
		t.Fatal("test did not reach gate and authorized handler")
	}
	for _, action := range approvals.actions {
		if action.Invocation.Tool != "command" {
			continue
		}
		if !action.Execution.Contained.HostExecution || action.Execution.Contained.FSJailed {
			t.Fatalf("authorization rewrote physical confinement facts: %+v", action.Execution.Contained)
		}
	}
}

// The gate reviews the boundary the spawn applies: Contained on the gated
// command is the projection of the request the handler's spawn finalizes, and
// it carries the attached root under a jailed, mediated boundary.
func TestGateContainedIsTheAppliedSpawnBoundary(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	if !confine.Available() {
		caps, _ := confine.LinuxCapabilities()
		t.Fatalf("confinement unavailable: %+v", caps)
	}
	root := t.TempDir()
	approvals := &containmentObservingGate{}
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	var applied []confine.Request
	testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		req, reject := tools.ConfineRequestForSpawn(ctx, tc, nil)
		if reject != nil {
			return "", reject
		}
		applied = append(applied, req)
		return "done", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 4)}, approvals)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
	}
	_, err := executor.Invoke(t.Context(), "command", map[string]any{"command": "printf fixture"}, tc)
	testutil.FailErr(t, "invoke command", err)
	if len(applied) != 1 {
		t.Fatalf("spawn finalized %d requests, want 1", len(applied))
	}
	var gated []hitl.Contained
	for _, action := range approvals.actions {
		if action.Invocation.Tool == "command" {
			gated = append(gated, action.Execution.Contained)
		}
	}
	if len(gated) == 0 {
		t.Fatal("the gate never saw the command")
	}
	want := hitl.ContainedForRequest(applied[0])
	for _, got := range gated {
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("gate Contained differs from the applied spawn request:\ngate:    %+v\napplied: %+v", got, want)
		}
		if !got.FSJailed || got.Egress != hitl.ContainedEgressProxy || !slices.Contains(got.Roots, fspath.CanonicalPath(root)) && !slices.Contains(got.Roots, root) {
			t.Fatalf("gate Contained is not the jailed, mediated root boundary: %+v", got)
		}
	}
}

// A socket the tool context names but this invocation never captured is not
// part of the applied boundary: the spawn refuses it with the typed socket
// code before anything launches.
func TestSpawnRefusesASocketTheBoundaryLacks(t *testing.T) {
	admissiontest.Enable(t)
	setSocketReferenceState(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	root := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "lyc-gc-") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "svc.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = ln.Close() })
	grant, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "resolve socket", err)

	approvals := &containmentObservingGate{}
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	launched := false
	var spawnReject *toolrejection.ToolReject
	testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		if _, reject := tools.ConfineRequestForSpawn(ctx, tc, nil); reject != nil {
			spawnReject = reject
			return "", reject
		}
		launched = true
		return "done", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 4)}, approvals)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
		Socket:   tools.InvocationSocket{SocketGrants: []confine.SocketGrant{grant}},
	}
	_, err = executor.Invoke(t.Context(), "command", map[string]any{"command": "printf fixture"}, tc)
	if launched {
		t.Fatal("a socket without a permit reached launch")
	}
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SandboxSocketPathChanged || spawnReject == nil {
		t.Fatalf("invoke = %v (spawn reject %+v), want a spawn refusal %s", err, spawnReject, policycode.SandboxSocketPathChanged)
	}
}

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
func (s *typedTerminal) MayReachShell(string, string) bool     { return !s.program }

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
	testutil.FailErr(t, "set the level", s.store.PutGlobal(settings.ApprovalConfig{Posture: posture}))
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
