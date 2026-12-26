package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSourceRecorderAssertionRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "source-recording-port-recovers-no-peer-capabilities")
	for _, tc := range []struct {
		name, body string
		want       invariantstest.Outcome
	}{
		{"direct", "_ = tc.Source.SourceLedger.(History)", invariantstest.Violates},
		{"alias", "ledger := tc.Source.SourceLedger; reader := ledger; _ = reader.(History)", invariantstest.Violates},
		{"type switch", "switch tc.Source.SourceLedger.(type) { case History: }", invariantstest.Violates},
		{"explicit port", "_ = tc.Source.History.Files.(History)", invariantstest.Passes},
		{"unrelated recorder", "_ = events.Recorder.(Events)", invariantstest.Passes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/fixture/source.go": "package fixture\nfunc check() { _ = tc.Source.SourceLedger; " + tc.body + " }",
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), tc.want, 1)
		})
	}
}

func TestBoundedTimeoutClaimRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "bounded-timeout-claims-construct-a-deadline")
	files := map[string]string{
		"lycaon/internal/project/project.go": `package project
import deadline "context"
func gitRemoteHash() { deadline.WithTimeout(nil, 0) }
`,
		"lycaon/internal/worker/queue.go": `package worker
import (
	"context"
	"time"
)
type SQLQueue struct{}
func (SQLQueue) Get() { context.WithDeadline(nil, time.Time{}) }
`,
		"lycaon/internal/llm/discovery.go": `package llm
import "context"
func fetchDiscoveredModels() { context.WithTimeout(nil, 0) }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/project/project.go": `package project; var other struct{ WithTimeout func(any, int) }; func gitRemoteHash() { other.WithTimeout(nil, 0) }`,
	})), check), invariantstest.Violates, 1)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/project/project.go": `package project; func renamed() {}`,
	})), check), invariantstest.MissesAnchor, 0)
}

func TestCommandNativeImportRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "command-imports-only-declared-native-seams")
	files := map[string]string{
		"lycaon/internal/tools/native/command/command.go": `package command
import (
	"strings"
	_ "github.com/lycaon/lycaon/internal/tools/native/terminal"
	_ "github.com/lycaon/lycaon/internal/tools/native/toolkit"
)
`,
		"lycaon/internal/tools/native/command/tooltest/fixture.go": `package tooltest
import _ "github.com/lycaon/lycaon/internal/tools/native"
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/tools/native/command/command_test.go": `package command_test
import (
	"strings"
	_ "github.com/lycaon/lycaon/internal/tools/native/command"
	_ "github.com/lycaon/lycaon/internal/tools/native"
	_ "github.com/lycaon/lycaon/internal/tools/native/survey"
)
`,
	})), check), invariantstest.Violates, 2)
}

func TestGitDoorChecksPackageInitializers(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "git-one-door")
	files := map[string]string{
		"lycaon/internal/gitexec/git.go": "package gitexec",
		"lycaon/internal/extpacks/git.go": `package extpacks
import "os/exec"
var cmd = exec.Command("git-lfs", "version")
func clone() { exec.CommandContext(nil, "git", "version") }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Violates, 2)
}

func TestUtilityLaneRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "curation-stays-on-the-admitted-turn")
	const (
		review = "lycaon/internal/workflow/review/review.go"
		turn   = "lycaon/internal/session/turnexecution/run.go"
		llm    = "lycaon/internal/llm/utility.go"
	)
	files := map[string]string{
		review: `package review
type ReviewEvidence struct{}
var curator struct{ Curate func() }
func StampFanoutExecuteOutput() {}
func (ReviewEvidence) StampEvidence() {}
func compileReviewLoopDigest() {}
`,
		"lycaon/internal/session/workeroutcomes/results.go": `package workeroutcomes
type Results struct{}
func (Results) EnvelopeForTerminal() {}
`,
		turn: `package turnexecution
type turns struct{}
func (turns) Begin(any) {}
type Service struct{ Turns turns }
func (*Service) executePromptRun(any) {}
var curation struct{ WithSession, WithLane func(any) any }
var other any
func (s *Service) Run(ctx any) {
	s.Turns.Begin(ctx)
	ctx = curation.WithSession(ctx)
	ctx = curation.WithLane(ctx)
	s.executePromptRun(ctx)
}
`,
		llm: `package llm
type RegistrySummarizer struct{}
func (*RegistrySummarizer) beginLaneCall() {}
func (*RegistrySummarizer) endLaneCall() {}
func (r *RegistrySummarizer) streamLite() { r.beginLaneCall(); r.endLaneCall() }
func (r *RegistrySummarizer) completeUtility() { r.beginLaneCall(); defer r.endLaneCall() }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	for _, tc := range []struct{ name, file, before, after string }{
		{"curation in review stamp", review, "StampEvidence() {}", "StampEvidence() { curator.Curate() }"},
		{"wrong context", turn, "s.executePromptRun(ctx)", "s.executePromptRun(other)"},
		{"out of order", turn, "ctx = curation.WithSession(ctx)\n\tctx = curation.WithLane(ctx)", "ctx = curation.WithLane(ctx)\n\tctx = curation.WithSession(ctx)"},
		{"mentions lane end without calling it", llm, "r.beginLaneCall(); r.endLaneCall()", "r.beginLaneCall(); _ = r.endLaneCall"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			changed := strings.Replace(files[tc.file], tc.before, tc.after, 1)
			if changed == files[tc.file] {
				t.Fatalf("fixture did not contain %q", tc.before)
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{tc.file: changed})), check), invariantstest.Violates, 1)
		})
	}
}

func TestRawSignalsRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "raw-process-signals-stay-in-platform-adapters"))
	check.Exempt = []invariants.Exemption{
		{Key: "internal/osprocess", Reason: "owns platform signaling"},
	}
	const config = "lycaon/.golangci.yml"
	files := map[string]string{
		"lycaon/unixstub/go.mod": "module golang.org/x/sys\n\ngo 1.26\n",
		"lycaon/unixstub/unix/unix.go": "package unix\n\n" +
			"func Kill(int, int) error { return nil }\n" +
			"func Killpg(int, int) error { return nil }\n" +
			"func PidfdSendSignal(int, int, any, int) error { return nil }\n",
		"lycaon/go.mod": invariantstest.FixtureModule + "\nrequire golang.org/x/sys v0.0.0\n\nreplace golang.org/x/sys => ./unixstub\n",
		config: `linters:
  enable: [forbidigo]
  settings:
    forbidigo:
      forbid:
        - pattern: ^syscall\.Kill$
        - pattern: ^(golang\.org/x/sys/)?unix\.(Kill|Killpg|PidfdSendSignal)$
        - pattern: ^os\.FindProcess$
`,
		"lycaon/internal/osprocess/signal_linux.go": `package osprocess
import "syscall"
func Signal() { syscall.Kill(1, 0) }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/cmd/app/main_linux.go": `package main
import (
	sys "syscall"
	"golang.org/x/sys/unix"
	"os"
)
func main() {
	sys.Kill(1, 0)
	unix.Killpg(1, 0)
	unix.PidfdSendSignal(1, 0, nil, 0)
	os.FindProcess(1)
}
`,
	})), check), invariantstest.Violates, 4)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		config: strings.ReplaceAll(files[config], `- pattern: ^os\.FindProcess$`, `# - pattern: ^os\.FindProcess$`),
	})), check), invariantstest.Violates, 1)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/osprocess/signal_linux.go": "package osprocess; func Signal() {}",
	})), check), invariantstest.StaleExemption, 0)
}

func TestPrivateGitUsesTheRecordedBranch(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "private-git-uses-the-recorded-branch")
	const file = "internal/tools/git.go"
	for _, tc := range []struct {
		name, input, extra string
		line               int
	}{
		{"branch", "tc.WorkerBranchID", "", 0},
		{"job", "tc.WorkerJobID", "", 4},
		{"second entrance", "tc.WorkerBranchID", "var other = git.PrepareViewGitOperation", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"lycaon/internal/layeredfs/privategit/git.go": "package privategit\nfunc PrepareManagerViewOperation(string) {}\nfunc PrepareViewGitOperation(string) {}",
				"lycaon/" + file: "package tools\nimport git \"github.com/lycaon/lycaon/internal/layeredfs/privategit\"\ntype Context struct { WorkerBranchID, WorkerJobID string }\nfunc PrepareGitView(tc Context) { git.PrepareManagerViewOperation(" + tc.input + ") }\n" + tc.extra,
			}
			res := invariants.Evaluate(invariantstest.Fixture(t, files), check)
			if tc.line == 0 {
				invariantstest.Expect(t, res, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, file, tc.line, "")
		})
	}
}

func TestPrivateGitEffects(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "private-git-effects")
	const file = "internal/layeredfs/privategit/view_registry.go"
	for _, tc := range []struct {
		name, body string
	}{
		{"binding", "c.RegisterSeedBase()"},
		{"second writer", "c.WriteFile()"},
		{"method value", "_ = c.Apply"},
		{"launch", "git.WithHostPurpose()"},
		{"launch alias", "_ = git.WithHostPurpose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"lycaon/internal/gitexec/git.go": "package gitexec; func WithHostPurpose() {}",
				"lycaon/internal/layeredfs/core.go": "package layeredfs; type Core struct{}; func (*Core) RegisterSeedBase() {}; func (*Core) WriteFile() {}; func (*Core) Apply() {}",
				"lycaon/" + file: `package privategit
import git "github.com/lycaon/lycaon/internal/gitexec"
import fs "github.com/lycaon/lycaon/internal/layeredfs"
func prepareManagedViewOperation() { git.WithHostPurpose() }
func command(c *fs.Core) { ` + tc.body + " }",
			}
			res := invariants.Evaluate(invariantstest.Fixture(t, files), check)
			if tc.name == "binding" {
				invariantstest.Expect(t, res, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, file, 5, "")
		})
	}
}
