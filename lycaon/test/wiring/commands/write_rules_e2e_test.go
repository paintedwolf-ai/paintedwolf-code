//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	refuseGenerated = "  - category: path\n    pattern: \"*.gen.ts\"\n    effect: deny\n"
	askGenerated    = "  - category: path\n    pattern: \"*.gen.ts\"\n    effect: ask\n"
	refuseWrites    = "  - category: tool\n    pattern: write\n    effect: deny\n"
)

func ruledHost(t *testing.T) *programHost {
	t.Helper()
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	return newProgramHost(t, gate.PostureBalanced)
}

// ruledSession starts a session whose folder holds one generated file.
func (p *programHost) ruledSession(t *testing.T, tool string, args map[string]any, approvals string) *commandProgramSession {
	t.Helper()
	dir := fspath.CanonicalPath(t.TempDir())
	for _, file := range []string{"notes.txt", "old.gen.ts", ".git/description"} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755))
		testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(dir, file), []byte("before"), 0o644))
	}
	s := p.withClientAt(t, dir, ruledCall("program-1", tool, args), wire.CreateSessionRequest{}, approvals)
	s.h.SeedProgress(t, t.Context(), s.session)
	return s
}

func ruledCall(id, tool string, args map[string]any) *llm.MockProvider {
	return llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: id, Name: tool, Args: args}}, FollowUpText: "Program finished.",
	}}})
}

func shell(line string) map[string]any {
	return map[string]any{"command": "external -- /bin/sh -c '" + line + "'"}
}

func (s *commandProgramSession) wrote(t *testing.T, name string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if os.IsNotExist(err) {
		return false
	}
	testutil.FailErr(t, "read "+name, err)
	return string(data) == "after"
}

// A program that a command starts keeps the approval rules about files, and
// nothing is asked before it.
func TestStartedCommandKeepsApprovalRules(t *testing.T) {
	p := ruledHost(t)
	for _, tc := range []struct{ name, rule, file string }{
		{"existing file", refuseGenerated, "old.gen.ts"},
		{"new file", refuseGenerated, "new.gen.ts"},
		{"every write", refuseWrites, "notes.txt"},
		{"Git's own files", refuseWrites, ".git/description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := shell("printf after > " + tc.file)
			ruled := p.ruledSession(t, "command", args, tc.rule)
			runCommandWithApprovals(t, ruled)
			if outcome := ruled.outcome(t, "program-1"); outcome.Status == 0 || ruled.wrote(t, tc.file) {
				t.Fatalf("the program wrote %s under the rule: %+v", tc.file, outcome)
			}
			free := p.ruledSession(t, "command", args, "")
			runCommandWithApprovals(t, free)
			if outcome := free.outcome(t, "program-1"); outcome.Status != 0 || !free.wrote(t, tc.file) {
				t.Fatalf("the program fails without the rule: %+v", outcome)
			}
		})
	}
	beside := p.ruledSession(t, "command", shell("printf after > notes.txt && cat old.gen.ts"), refuseGenerated)
	runCommandWithApprovals(t, beside)
	if outcome := beside.outcome(t, "program-1"); outcome.Status != 0 || outcome.Stdout != "before" || !beside.wrote(t, "notes.txt") {
		t.Fatalf("the rule holds more than its files: %+v", outcome)
	}
}

// refusedForReview runs the pending call, whose program may not write file, and
// returns the review of its refused write.
func (s *commandProgramSession) refusedForReview(t *testing.T, call, file string) wire.CheckpointEvent {
	t.Helper()
	card, done := s.promptUntilApproval(t)
	testutil.FailErr(t, "run the program", <-done)
	if s.outcome(t, call).Status == 0 || s.wrote(t, file) {
		t.Fatalf("%s was written before its review", file)
	}
	kind := wire.CheckpointKindToolApproval
	cards, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
	testutil.FailErr(t, "list reviews", err)
	subjects := card.ToolApproval.Plan.PathSubjects
	if len(cards) != 1 || len(subjects) != 1 || subjects[0].Path != filepath.Join(s.dir, file) || !subjects[0].Exact || subjects[0].Folder {
		t.Fatalf("%d reviews, the first names %+v", len(cards), subjects)
	}
	return card
}

// A refused write under a rule that asks leads to one review of exactly that
// file. The approval opens it and no file beside it.
func TestRefusedWriteIsReviewedForItsFile(t *testing.T) {
	p := ruledHost(t)
	for _, file := range []string{"old.gen.ts", "new.gen.ts"} {
		t.Run(file, func(t *testing.T) {
			args := shell("printf after > " + file)
			s := p.ruledSession(t, "command", args, askGenerated)
			card := s.refusedForReview(t, "program-1", file)
			authority := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority
			_, err := authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, card.ID, card.ToolApproval.Plan.RecommendedOptionID, hitl.HumanApproval().WithPathRungs([]int{0}))
			testutil.FailErr(t, "approve the file", err)

			p.models.use(s.session, ruledCall("program-2", "command", args))
			runCommandWithApprovals(t, s)
			if outcome := s.outcome(t, "program-2"); outcome.Status != 0 || !s.wrote(t, file) {
				t.Fatalf("the approved file stayed closed: %+v", outcome)
			}
			p.models.use(s.session, ruledCall("program-3", "command", shell("printf after > other.gen.ts")))
			s.refusedForReview(t, "program-3", "other.gen.ts")
		})
	}
}

// A call that names the file up front gets its one question then.
func TestNamedRuledFileIsAskedOnce(t *testing.T) {
	p := ruledHost(t)
	args := shell("printf after > old.gen.ts")
	for _, tc := range []struct {
		name, rule string
		answers    []string
		written    bool
	}{
		{"approved", askGenerated, []string{"once"}, true},
		{"declined", askGenerated, []string{"decline"}, false},
		{"refused by a rule", askGenerated + refuseGenerated, nil, false},
		{"no rule", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.ruledSession(t, "command", args, tc.rule)
			args := map[string]any{"command": args["command"], "capability_request": map[string]any{"write_root": filepath.Join(s.dir, "old.gen.ts")}}
			p.models.use(s.session, ruledCall("program-1", "command", args))
			runCommandWithApprovals(t, s, tc.answers...)
			if s.wrote(t, "old.gen.ts") != tc.written {
				t.Fatalf("written = %t, want %t", !tc.written, tc.written)
			}
		})
	}
}

// Without a boundary nothing can hold the program, so it does not start.
func TestRuledProgramNeedsBoundary(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	t.Setenv("LYCAON_SANDBOX", "off")
	args := shell("printf after > notes.txt")
	free := p.ruledSession(t, "command", args, "")
	runCommandWithApprovals(t, free)
	if !free.wrote(t, "notes.txt") {
		t.Fatal("the program fails without a rule")
	}
	ruled := p.ruledSession(t, "command", args, refuseGenerated)
	runCommandWithApprovals(t, ruled)
	outcome := ruled.outcome(t, "program-1")
	if ruled.wrote(t, "notes.txt") || outcome.Refusal == nil || outcome.Refusal.Code != policycode.ApprovalRuleDenied.String() {
		t.Fatalf("the program ran with nothing to hold it: %+v", outcome)
	}
}

// A rule that appears while a job runs stops it when the job could still write
// what the rule refuses, and leaves a job that already keeps it.
func TestNewRuleStopsRunningJob(t *testing.T) {
	p := ruledHost(t)
	loop := map[string]any{"command": "external -- /bin/sh -c 'printf after > started; while :; do sleep 1; done' &"}
	open := p.ruledSession(t, "command", loop, "")
	held := p.ruledSession(t, "command", loop, refuseGenerated)
	jobs := p.h.Sessions.Manager.Processes.Background
	handles := map[*commandProgramSession]string{}
	for _, s := range []*commandProgramSession{open, held} {
		runCommandWithApprovals(t, s)
		testutil.WaitFor(t, "the job runs", func() bool { return s.wrote(t, "started") })
		active := jobs.ActiveJobs(s.session)
		if len(active) != 1 {
			t.Fatalf("jobs = %+v, want one", active)
		}
		handles[s] = active[0].Handle
	}
	testutil.FailErr(t, "add the rule", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{
		Posture: gate.PostureBalanced,
		Rules:   []settings.ApprovalRule{{Category: settings.ApprovalCategoryPath, Pattern: "*.gen.ts", Effect: settings.ApprovalEffectDeny}},
	}))
	_, stopped, err := jobs.Lifecycle.Wait(t.Context(), open.session, handles[open])
	testutil.FailErr(t, "wait for the job", err)
	result, err := jobs.Output.ReadCommandOutput(t.Context(), open.session, handles[open], 0)
	testutil.FailErr(t, "read the job", err)
	if !stopped || result.TerminationReason != bgprocess.TerminationRuleChanged {
		t.Fatalf("stopped = %t, output = %+v", stopped, result)
	}
	if len(jobs.ActiveJobs(held.session)) != 1 {
		t.Fatal("a job that already kept the rule was stopped")
	}
}

// A terminal the agent opens keeps the same rules.
func TestOpenedTerminalKeepsWriteRules(t *testing.T) {
	p := ruledHost(t)
	allow := "  - category: tool\n    pattern: terminal_open\n    effect: allow\n"
	args := map[string]any{"command": "/bin/sh -c 'printf after > old.gen.ts; printf after > new.gen.ts; printf after > notes.txt'"}
	for _, tc := range []struct {
		name, rule string
		ruled      bool
	}{{"rule", refuseGenerated, true}, {"no rule", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.ruledSession(t, "terminal_open", args, allow+tc.rule)
			runCommandWithApprovals(t, s)
			testutil.WaitFor(t, "the program ends", func() bool { return s.wrote(t, "notes.txt") })
			for _, file := range []string{"old.gen.ts", "new.gen.ts"} {
				if s.wrote(t, file) == tc.ruled {
					t.Errorf("%s written = %t: %s", file, !tc.ruled, strings.TrimSpace(rawToolResult(t, s.h, s.session, "program-1")))
				}
			}
		})
	}
}

// Git keeps working under a rule about files, reads under a rule against every
// write, and changes nothing there.
func TestGitUnderWriteRules(t *testing.T) {
	p := ruledHost(t)
	const commit = "printf after > notes.txt && git add notes.txt && git commit -q -m agent"
	// Git's own folder holds the program itself; the one on a macOS PATH is a
	// launcher that writes elsewhere first.
	external := "external -- /bin/sh -c 'PATH=" + strings.TrimSpace(gittest.Run(t, t.TempDir(), "--exec-path")) +
		":$PATH; printf after > notes.txt; git add notes.txt; git commit -q -m agent'"
	for _, tc := range []struct {
		name, rule, command string
		works, commits      bool
	}{
		{"status under a rule against writes", refuseWrites, "git status --short", true, false},
		{"commit under a rule against writes", refuseWrites, commit, false, false},
		{"started commit under a rule against writes", refuseWrites, external, false, false},
		{"commit beside ruled files", refuseGenerated, commit, true, true},
		{"started commit beside ruled files", refuseGenerated, external, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.program(t, tc.command, tc.rule)
			gittest.InitCommit(t, s.dir, "seed")
			before := gittest.Run(t, s.dir, "rev-parse", "HEAD")
			gittest.Run(t, s.dir, "config", "user.name", "Pat")
			gittest.Run(t, s.dir, "config", "user.email", "pat@example.com")
			runCommandWithApprovals(t, s)
			if tc.works {
				if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
					t.Fatalf("status = %d: %+v", outcome.Status, outcome)
				}
			}
			if after := gittest.Run(t, s.dir, "rev-parse", "HEAD"); (after != before) != tc.commits {
				t.Fatalf("committed = %t, want %t", !tc.commits, tc.commits)
			}
			if s.wrote(t, "notes.txt") != tc.commits {
				t.Fatalf("notes.txt written = %t, want %t", !tc.commits, tc.commits)
			}
		})
	}
}
