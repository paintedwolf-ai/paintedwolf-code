package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// toolRecordingGate collects the operations a program dispatched.
type toolRecordingGate struct {
	hitl.ApprovalGate
	mu    sync.Mutex
	tools map[string]bool
}

func (g *toolRecordingGate) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.mu.Lock()
	g.tools[action.Invocation.Tool] = true
	g.mu.Unlock()
	return g.ApprovalGate.Evaluate(ctx, action)
}

func (g *toolRecordingGate) take() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for name := range g.tools {
		out = append(out, name)
	}
	g.tools = map[string]bool{}
	return out
}

// Every approval, denial, host refusal and early consumer exit in Ask mode
// ends in one program outcome, never an error from the call, and leaves no
// child execution unsettled. A stop inside a stream still stops the program; a
// consumer closing a stream early does not. The host refusal is a raw read of
// a session database, which the host refuses before any approval.
func TestAskModeStopsSettleAsTypedOutcomes(t *testing.T) {
	const repeats = 3
	f := newComposedProgramFixture(t)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	gate := &toolRecordingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources()), tools: map[string]bool{}}
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	private := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "database storage", os.MkdirAll(private, 0o700))
	databases := workspace.NewDirectory(private, nil)
	defer databases.Close()
	frame, err := databases.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "bind databases", err)
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.AskMode, tc.Source.ReadOnly = true, true
		tc.Host.Databases = frame
	}
	testutil.FailErr(t, "seed input", os.WriteFile(filepath.Join(f.Dir, "in.txt"), []byte("b:2\na:1\nt:3\n"), 0o600))
	outside := filepath.Join(t.TempDir(), "outside.txt")
	testutil.FailErr(t, "seed outside file", os.WriteFile(outside, []byte("o\n"), 0o600))

	run := func(source string) command.ProgramOutcome {
		t.Helper()
		raw, err := f.Call(t, t.Context(), source)
		if err != nil {
			t.Fatalf("%s: the call returned an error instead of an outcome: %v", source, err)
		}
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode "+source, json.Unmarshal([]byte(raw), &out))
		var unsettled int
		testutil.FailErr(t, "count unsettled children", f.Database.QueryRowContext(t.Context(),
			`SELECT count(*) FROM invocation_program_executions WHERE program_id=? AND state IN ('prepared','waiting','running')`, out.ProgramID).Scan(&unsettled))
		if unsettled != 0 {
			t.Fatalf("%s: %d child executions left unsettled: %+v", source, unsettled, out)
		}
		return out
	}
	stopped := func(source string, out command.ProgramOutcome) {
		t.Helper()
		if out.StopCode == "" || out.Refusal == nil || out.Status == 0 {
			t.Errorf("%s: want a typed stop, got %+v", source, out)
		}
	}

	// Producers write at least one line; the last never ends on its own.
	producers := []string{"cat in.txt", "grep -n t in.txt | cut -d: -f1", "sort in.txt", "awk -F: '{print $2}' in.txt", "while true; do printf 'y\\n'; done"}
	// Each shape places a producer where a consumer reads; S is the operand.
	shapes := []func(producer, consumer string) string{
		func(p, c string) string { return strings.Replace(c, "S", "<("+p+")", 1) },
		func(p, c string) string { return strings.Replace(c, "S", "<(cat <("+p+"))", 1) },
		func(p, c string) string { return p + " | " + strings.Replace(c, "S", "-", 1) },
	}
	readers := []string{"cat S", "wc -l S", "grep t S", "sort S", "head -n 1 S", "awk '{print}' S"}
	earlyExits := []string{"head -n 1 S", "awk 'NR==1{print; exit}' S"}

	gate.take()
	producerTools := map[string][]string{}
	for _, producer := range producers[:len(producers)-1] {
		run(producer)
		producerTools[producer] = gate.take()
	}

	counts := map[string]int{}
	for i := 0; i < repeats; i++ {
		for _, shape := range shapes {
			for _, producer := range producers {
				// An outside-root operand stops the consumer at approval.
				for _, reader := range readers {
					source := shape(producer, reader+" "+outside)
					stopped(source, run(source))
					counts["approval"]++
				}
				// A protected database operand is refused by the host.
				for _, reader := range readers {
					source := shape(producer, reader+` "$db/root.db"`)
					out := run(source)
					stopped(source, out)
					if out.StopCode != policycode.CommandDatabaseOperandProtected.String() || out.Refusal == nil || out.Refusal.Code != policycode.CommandDatabaseOperandProtected.String() || out.Refusal.Details[string(projectpaths.DatabaseRawRead)] != true {
						t.Errorf("%s: want the raw read refusal %s, got %+v", source, policycode.CommandDatabaseOperandProtected, out)
					}
					counts["host"]++
				}
				// Early exits close the stream and complete normally.
				for _, consumer := range earlyExits {
					source := shape(producer, consumer)
					out := run(source)
					if out.StopCode != "" || out.Refusal != nil || out.Status != 0 || strings.Count(out.Stdout, "\n") != 1 {
						t.Errorf("%s: want one line and status 0, got %+v", source, out)
					}
					counts["early_exit"]++
				}
				// Rules on the producer's own operations stop it inside the
				// stream; the stop reaches the program.
				for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
					names := producerTools[producer]
					if len(names) == 0 {
						continue
					}
					var rules []settings.ApprovalRule
					for _, name := range names {
						rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: name, Effect: effect})
					}
					testutil.FailErr(t, "set producer rules", store.PutGlobal(settings.ApprovalConfig{Rules: rules}))
					for _, consumer := range earlyExits {
						source := shape(producer, consumer)
						out := run(source)
						stopped(source, out)
						if out.StopCode == policycode.CommandDatabaseOperandProtected.String() {
							t.Errorf("%s (%s): stopped by unrelated database rule instead of producer rule: %+v", source, effect, out)
						}
						if out.StopCode != policycode.ApprovalDenied.String() && out.Refusal.Code != policycode.ApprovalDenied.String() && !strings.Contains(out.StopCode, "DENIED") && !strings.Contains(out.StopCode, "APPROVAL") {
							t.Errorf("%s (%s): stop code %q / refusal %q does not match producer approval rule", source, effect, out.StopCode, out.Refusal.Code)
						}
						counts[string(effect)]++
					}
					testutil.FailErr(t, "clear producer rules", store.PutGlobal(settings.ApprovalConfig{}))
				}
			}
		}
	}
	if counts["approval"] == 0 || counts["host"] == 0 || counts["early_exit"] == 0 || counts[string(settings.ApprovalEffectAsk)] == 0 || counts[string(settings.ApprovalEffectDeny)] == 0 {
		t.Fatalf("matrix lost a stop kind: %v", counts)
	}
	t.Logf("runs by stop kind: %v (repeats=%d)", counts, repeats)
}
