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
			result := invariants.Evaluate(invariantstest.Fixture(t, files), check)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				col := result.Violations[0].Column
				if col <= 0 {
					t.Fatalf("expected non-zero column for source.go:2")
				}
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/fixture/source.go", 2, col, invariants.ID{Call: "check", Finding: "violation", Key: "internal/fixture/source.go:check"})
			}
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
type TaskReads struct{}
func (TaskReads) Get() { context.WithDeadline(nil, time.Time{}) }
`,
		"lycaon/internal/llm/discovery.go": `package llm
import "context"
func fetchDiscoveredModels() { context.WithTimeout(nil, 0) }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/project/project.go": `package project; var other struct{ WithTimeout func(any, int) }; func gitRemoteHash() { other.WithTimeout(nil, 0) }`,
	})), check)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/project/project.go", 1, 66, invariants.ID{Call: "check", Finding: "violation", Key: "internal/project/project.go:gitRemoteHash"})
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
	result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		"lycaon/internal/tools/native/command/command_test.go": `package command_test
import (
	"strings"
	_ "github.com/lycaon/lycaon/internal/tools/native/command"
	_ "github.com/lycaon/lycaon/internal/tools/native"
	_ "github.com/lycaon/lycaon/internal/tools/native/survey"
)
`,
	})), check)
	invariantstest.Expect(t, result, invariantstest.Violates, 2)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/tools/native/command/command_test.go", 5, 2, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/native/command/command_test.go:<package>"})
}

func TestGitDoorChecksPackageInitializers(t *testing.T) {
	t.Parallel()
	check := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "git-one-door"))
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
			result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{tc.file: changed})), check)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			if tc.file == review {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/workflow/review/review.go", 4, 41, invariants.ID{Call: "check", Finding: "violation", Key: "ReviewEvidence.StampEvidence"})
			}
		})
	}
}

func TestRawSignalsRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "raw-process-signals-stay-in-platform-adapters"))
	check.Exempt = []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/exec/internal/procsignal", Reason: "sends the signals of internal/exec"},
		{Call: "check", Finding: "violation", Key: "internal/osprocess", Reason: "owns platform signaling"},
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
		"lycaon/internal/exec/internal/procsignal/signal_linux.go": `package procsignal
import "syscall"
func Signal() { syscall.Kill(1, 0) }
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
		"lycaon/internal/exec/internal/procsignal/signal_linux.go": "package procsignal; func Signal() {}",
	})), check), invariantstest.StaleExemption, 0)
}

func TestGitConfigArgvRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "git-one-door"))
	for _, tc := range []struct {
		name string
		body string
		want invariantstest.Outcome
	}{
		{"audit", `return []string{"config", "--local", "--list", "--name-only", "--null"}, nil`, invariantstest.Passes},
		{"audit-name write", `return []string{"config", "--local", "user.name", "Changed"}, nil`, invariantstest.Violates},
		{"list", `return []string{"config", "--local", "--list"}, nil`, invariantstest.Passes},
		{"get", `return []string{"config", "--local", "--get", "--", key}, nil`, invariantstest.Passes},
		{"regexp", `return []string{"config", "--local", "--get-regexp", "--", key}, nil`, invariantstest.Passes},
		{"write", `return []string{"config", "--local", "user.name", "Changed"}, nil`, invariantstest.Violates},
		{"unset", `return []string{"config", "--local", "--unset", key}, nil`, invariantstest.Violates},
		{"mixed", `return []string{"config", "--local", "--list", "--unset", key}, nil`, invariantstest.Violates},
		{"global", `return []string{"config", "--global", "--get", "--", key}, nil`, invariantstest.Violates},
		{"missing separator", `return []string{"config", "--local", "--get", key}, nil`, invariantstest.Violates},
		{"non-separator fourth element", `return []string{"config", "--local", "--get", "user.name", key}, nil`, invariantstest.Violates},
		{"dynamic action", `return []string{"config", "--local", key}, nil`, invariantstest.Violates},
		{"dynamic tail", `return append([]string{"config", "--local", "--list"}, tail...), nil`, invariantstest.Violates},
		{"prefix", `return append([]string{"config", "--local", "--get", "--"}, tail...), nil`, invariantstest.Violates},
		{"extra operand", `return []string{"config", "--local", "--get", "--", key, key}, nil`, invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fnName := "query"
			if tc.name == "audit-name write" {
				fnName = "repoConfigAuditArgv"
			}
			files := map[string]string{
				"lycaon/internal/gitexec/git.go":    "package gitexec",
				"lycaon/internal/fixture/config.go": "package fixture\nfunc " + fnName + "(key string, tail []string) ([]string, error) {" + tc.body + "}\n",
			}
			wantCount := 0
			if tc.want == invariantstest.Violates {
				wantCount = 1
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), tc.want, wantCount)
		})
	}
}

func TestAgentDoorsCatchEveryUseShape(t *testing.T) {
	t.Parallel()
	effectsCheck := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "agent-effects-through-their-doors"))
	fsCheck := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "agent-adapters-reach-files-through-the-door"))

	effectsAnchors := map[string]string{
		"lycaon/internal/exec/exec.go":                 "package exec\nfunc HostLaunch() {}\n",
		"lycaon/internal/gitexec/gitexec.go":           "package gitexec\nfunc WithHostPurpose() {}\n",
		"lycaon/internal/outboundhttp/outboundhttp.go": "package outboundhttp\n",
		"lycaon/internal/webresearch/stub.go":          "package webresearch\n",
		"lycaon/internal/tools/native/stub.go":         "package native\n",
		"lycaon/internal/httpaction/stub.go":           "package httpaction\n",
		"lycaon/internal/commandprogram/stub.go":       "package commandprogram\n",
	}
	fsAnchors := map[string]string{
		"lycaon/internal/fseffect/fseffect.go":               "package fseffect\n",
		"lycaon/internal/tools/projectpaths/projectpaths.go": "package projectpaths\n",
		"lycaon/internal/httpaction/stub.go":                 "package httpaction\n",
		"lycaon/internal/commandprogram/stub.go":             "package commandprogram\n",
	}

	t.Run("effects shapes", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(effectsAnchors, map[string]string{
			"lycaon/internal/toolexecution/fixture.go": `package toolexecution
import (
	run "os/exec"
	"net"
	"net/http"
)
var start = run.Command
var hidden = func() { _, _ = net.Dial("tcp", "example.test:80") }
func direct() { _ = run.CommandContext(nil, "sh") }
func client() { _ = http.DefaultClient; _ = &http.Client{}; _ = net.Dialer{} }
`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), effectsCheck)
		invariantstest.Expect(t, res, invariantstest.Violates, 6)
	})

	t.Run("effects dot import", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(effectsAnchors, map[string]string{
			"lycaon/internal/toolexecution/dot.go": `package toolexecution
import . "os/exec"
func f() { _ = Command("sh") }
`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), effectsCheck)
		invariantstest.Expect(t, res, invariantstest.Violates, 2)
	})

	t.Run("effects clean", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(effectsAnchors, map[string]string{
			"lycaon/internal/toolexecution/clean.go": `package toolexecution
import "os"
func ok() { _ = os.Getenv("HOME") }
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), effectsCheck), invariantstest.Passes, 0)
	})

	t.Run("filesystem shapes", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(fsAnchors, map[string]string{
			"lycaon/internal/tools/native/fixture.go": `package native
import fs "os"
var open = fs.Open
var remove = func(p string) error { return fs.Remove(p) }
func write() { _ = fs.WriteFile("a", nil, 0o600) }
`,
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), fsCheck)
		invariantstest.Expect(t, res, invariantstest.Violates, 3)
	})

	t.Run("filesystem clean", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(fsAnchors, map[string]string{
			"lycaon/internal/tools/native/clean.go": `package native
import "os"
func ok() { _ = os.Getenv("HOME") }
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), fsCheck), invariantstest.Passes, 0)
	})
}

func TestPrivateGitUsesTheRecordedBranch(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "private-git-uses-the-recorded-branch")
	const file = "internal/tools/git.go"
	for _, tc := range []struct {
		name, input, extra string
		line, col          int
		site               string
	}{
		{"branch", "tc.WorkerBranchID", "", 0, 0, ""},
		{"job", "tc.WorkerJobID", "", 4, 39, "PrepareGitView"},
		{"second entrance", "tc.WorkerBranchID", "var other = git.PrepareViewGitOperation", 5, 17, "<package>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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
			invariantstest.ExpectSite(t, res.Violations, "lycaon/"+file, tc.line, tc.col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":" + tc.site})
		})
	}
}

func TestPrivateGitEffects(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "private-git-effects")
	const file = "internal/layeredfs/privategit/view_registry.go"
	for _, tc := range []struct {
		name, body string
		col        int
	}{
		{"binding", "c.RegisterSeedBase()", 0},
		{"second writer", "c.WriteFile()", 30},
		{"method value", "_ = c.Apply", 34},
		{"launch", "git.WithHostPurpose()", 32},
		{"launch alias", "_ = git.WithHostPurpose", 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/gitexec/git.go":    "package gitexec; func WithHostPurpose() {}",
				"lycaon/internal/layeredfs/core.go": "package layeredfs; type Core struct{}; func (*Core) RegisterSeedBase() {}; func (*Core) WriteFile() {}; func (*Core) Apply() {}",
				"lycaon/internal/layeredfs/privategit/check_repo.go": `package privategit
import git "github.com/lycaon/lycaon/internal/gitexec"
type checkRepo struct{}
func (*checkRepo) run() { git.WithHostPurpose() }
`,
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
			invariantstest.ExpectSite(t, res.Violations, "lycaon/"+file, 5, tc.col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":command"})
		})
	}
}
