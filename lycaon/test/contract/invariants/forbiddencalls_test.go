package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
)

var goleakTree = map[string]string{
	"lycaon/internal/testutil/resourceguard/leakcheck.go": "package resourceguard\nimport \"go.uber.org/goleak\"\nfunc VerifyNoLeaks() { goleak.VerifyNone(nil) }\n",
	"lycaon/go.mod":                       "module github.com/lycaon/lycaon\n\ngo 1.26\n\nrequire go.uber.org/goleak v0.0.0\n\nreplace go.uber.org/goleak => ./third_party/goleak\n",
	"lycaon/third_party/goleak/go.mod":    "module go.uber.org/goleak\n\ngo 1.26\n",
	"lycaon/third_party/goleak/goleak.go": "package goleak\n\nfunc VerifyNone(any) {}\n",
	"lycaon/internal/app/app_test.go":     "package app\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
}

// Tests reach goleak only through the shared guard.
func TestGoleakThroughTestutil(t *testing.T) {
	t.Parallel()
	goleak := invariantstest.Rule(t, forbiddencalls.Family, "goleak-through-testutil")
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {rule: goleak, files: goleakTree, want: invariantstest.Passes},
		"seeded violation": {rule: goleak, files: invariantstest.With(goleakTree, map[string]string{
			"lycaon/internal/app/app_test.go": "package app\n\nimport leak \"go.uber.org/goleak\"\n\nfunc helper() { leak.VerifyNone(nil) }\n",
		}), want: invariantstest.Violates},
		"shared helper outside the guard": {rule: goleak, files: invariantstest.With(goleakTree, map[string]string{
			"lycaon/internal/testutil/helper.go": "package testutil\n\nimport leak \"go.uber.org/goleak\"\n\nfunc helper() { leak.VerifyNone(nil) }\n",
		}), want: invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, result, tc.want, 0)
			if tc.want == invariantstest.Violates {
				file := "internal/app/app_test.go"
				if name == "shared helper outside the guard" {
					file = "internal/testutil/helper.go"
				}
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 5, 22, invariants.ID{Call: "check", Finding: "violation", Key: file})
			}
		})
	}
}

// Each way to write a change that a stopped request could interrupt is found.
func TestGitChangesRuleFindsEachInterruptibleChange(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "git-changes-finish-once-begun")
	header := "package git\n\nimport (\n\t\"context\"\n\t\"github.com/lycaon/lycaon/internal/gitexec\"\n\t\"github.com/lycaon/lycaon/internal/gitlease\"\n\t\"github.com/lycaon/lycaon/internal/gitstate\"\n)\n\n" +
		"var _, _, _ = gitexec.Run, gitlease.Repository, gitstate.BeginMutation\n\n"
	tree := map[string]string{
		"lycaon/internal/gitstate/mutation.go": "package gitstate\n\nimport \"context\"\n\ntype Effect struct{ context.Context }\n\nfunc BeginMutation(ctx context.Context) Effect { return Effect{ctx} }\n\nfunc Rehearse(ctx context.Context) Effect { return Effect{ctx} }\n",
		"lycaon/internal/gitlease/lease.go":    "package gitlease\n\nimport \"context\"\n\nfunc Repository(context.Context) {}\n\nfunc Path(context.Context) {}\n",
		"lycaon/internal/gitexec/gitexec.go":   "package gitexec\n\nimport \"context\"\n\nfunc Run(context.Context, string, []string) {}\n\nfunc RunTo(context.Context, string, []string) {}\n\nfunc RunRecords(context.Context, string, []string) {}\n\nfunc Change(context.Context, string, []string) {}\n",
		"lycaon/internal/git/doors.go":         "package git\n\nimport \"context\"\n\nfunc restoreGit(context.Context, string, any, ...string) {}\n\nfunc gitPaths(context.Context, string, ...string) {}\n\nfunc bisectLines(context.Context, string, []string) {}\n",
	}
	rule.Exempt = nil
	for name, tc := range map[string]struct {
		body string
		want invariantstest.Outcome
		line int
	}{
		"a change through its effect":       {"gitlease.Repository(ctx)\n\teffect := gitstate.BeginMutation(ctx)\n\tgitexec.Change(effect, dir, []string{\"merge\"})\n\tgitexec.Run(effect, dir, []string{\"--literal-pathspecs\", \"status\"})", invariantstest.Passes, 0},
		"a lease without a change begun":    {"gitlease.Repository(ctx)", invariantstest.Violates, 13},
		"the request used after it":         {"effect := gitstate.BeginMutation(ctx)\n\t_ = effect\n\tgitexec.Run(ctx, dir, []string{\"status\"})", invariantstest.Violates, 15},
		"a change run as a read":            {"gitexec.Run(ctx, dir, []string{\"checkout\", \"main\"})", invariantstest.Violates, 13},
		"a change run as a read, by a name": {"args := append([]string{\"merge\"}, dir)\n\tgitexec.Run(ctx, dir, args)", invariantstest.Violates, 14},
		"the changing form of a read":       {"gitexec.Run(ctx, dir, []string{\"worktree\", \"remove\", dir})", invariantstest.Violates, 13},
		"a rehearsal in place of a change":  {"gitexec.Change(gitstate.Rehearse(ctx), dir, []string{\"checkout\"})", invariantstest.Violates, 13},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := invariantstest.With(tree, map[string]string{
				"lycaon/internal/git/change.go": header + "func change(ctx context.Context, dir string) {\n\t" + tc.body + "\n}\n",
			})
			res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, res, tc.want, 0)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/git/change.go", tc.line, res.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: "internal/git/change.go:change"})
			}
		})
	}
}

// A change that can write files in the folder and never asks what it would
// replace is found, also where a helper runs the command.
func TestIgnoredFilesRuleFindsAChangeThatNeverAsks(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "git-changes-ask-for-ignored-files")
	rule.Exempt = nil
	for name, tc := range map[string]struct {
		body string
		want invariantstest.Outcome
		line int
	}{
		"a change that asks":       {"refuseReplacingIgnored()\n\tgitstate.BeginMutation()\n\tgitexec.Change(dir, dir, []string{\"merge\"})", invariantstest.Passes, 0},
		"a change of the index":    {"gitstate.BeginMutation()\n\tgitexec.Change(dir, dir, []string{\"--literal-pathspecs\", \"add\"})", invariantstest.Passes, 0},
		"a checkout":               {"gitstate.BeginMutation()\n\tgitexec.Change(dir, dir, []string{\"checkout\"})", invariantstest.Violates, 17},
		"a checkout in a helper":   {"gitstate.BeginMutation()\n\thelper(dir)", invariantstest.Violates, 17},
		"a removed worktree":       {"gitstate.BeginMutation()\n\tgitexec.Change(dir, dir, []string{\"worktree\", \"remove\", dir})", invariantstest.Violates, 17},
		"arguments it cannot read": {"gitstate.BeginMutation()\n\tgitexec.Change(dir, dir, args)", invariantstest.Violates, 17},
		"a change handed to it":    {"gitstate.BeginMutation()\n\thanded()", invariantstest.Violates, 17},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/gitstate/mutation.go": "package gitstate\n\nfunc BeginMutation() {}\n",
				"lycaon/internal/gitexec/gitexec.go":   "package gitexec\n\nfunc Change(string, string, []string) {}\n\nfunc ChangeTo(string, string, []string) {}\n",
				"lycaon/internal/git/change.go": "package git\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/gitexec\"\n\t\"github.com/lycaon/lycaon/internal/gitstate\"\n)\n\n" +
					"var _ = gitexec.Change\n\nfunc refuseReplacingIgnored() {}\n\nfunc changeGit(string, string, any, ...string) {}\n\nfunc helper(dir string) { gitexec.Change(dir, dir, []string{\"restore\"}) }\n\n" +
					"func change(dir string, args []string, handed func()) {\n\t" + tc.body + "\n}\n",
			}), rule)
			invariantstest.Expect(t, res, tc.want, 0)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/git/change.go", tc.line, res.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: "internal/git/change.go:change"})
			}
		})
	}
}

var execStub = "package exec\n\ntype ExecOpts struct {\n\tDir    string\n\tLaunch any\n}\n\n" +
	"type Prepared struct{}\n\nfunc (Prepared) Start() error { return nil }\nfunc (Prepared) Run() error { return nil }\n" +
	"func (Prepared) Output() ([]byte, error) { return nil, nil }\nfunc (Prepared) CombinedOutput() ([]byte, error) { return nil, nil }\n" +
	"func (Prepared) Wait() error { return nil }\n\n" +
	"func PrepareCommand(any, string, []string, ExecOpts) (Prepared, func(), error) { return Prepared{}, nil, nil }\n" +
	"func StartPrepared(any, Prepared) {}\n"

// A prepared command starts through the lifecycle; its native Start, Run,
// Output and CombinedOutput are bypasses, Wait and StartPrepared are not.
func TestProcessLaunchRejectsPreparedStartBypasses(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/exec/exec.go": execStub,
		"lycaon/internal/fixture/launch.go": "package fixture\n\nimport process \"github.com/lycaon/lycaon/internal/exec\"\n\n" +
			"func example() {\n\tcmd, cleanup, err := process.PrepareCommand(nil, \"fixture\", nil, process.ExecOpts{Launch: 1})\n" +
			"\t_, _ = cleanup, err\n\tcmd.Start(); cmd.Run(); cmd.Output(); cmd.CombinedOutput(); cmd.Wait()\n" +
			"\tprocess.StartPrepared(nil, cmd)\n}\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "process-launches-use-the-typed-door"))), invariantstest.Violates, 4)
}

// Only a package that starts a prepared service is held to its typed wait.
func TestPreparedServicesEndAtTheTypedDoor(t *testing.T) {
	t.Parallel()
	const door = "package exec\n\nimport \"os/exec\"\n\nfunc StartPrepared(*exec.Cmd) {}\nfunc StartPreparedWith(*exec.Cmd) {}\nfunc WaitPrepared(*exec.Cmd) {}\n"
	const head = "package fixture\n\nimport (\n\t\"os/exec\"\n\n\tprocess \"github.com/lycaon/lycaon/internal/exec\"\n)\n\nvar _ = process.WaitPrepared\n\n"
	for name, tc := range map[string]struct {
		body string
		want invariantstest.Outcome
		hits int
	}{
		"typed wait":                    {"func serve(cmd *exec.Cmd) { process.StartPrepared(cmd); process.WaitPrepared(cmd) }\n", invariantstest.Passes, 0},
		"native wait":                   {"func serve(cmd *exec.Cmd) { process.StartPrepared(cmd); _ = cmd.Wait() }\n", invariantstest.Violates, 1},
		"native wait in another method": {"type service struct{ cmd *exec.Cmd }\n\nfunc (s service) start() { process.StartPreparedWith(s.cmd) }\n\nfunc (s service) reap() { _ = s.cmd.Wait() }\n", invariantstest.Violates, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{"lycaon/internal/exec/exec.go": door, "lycaon/internal/fixture/serve.go": head + tc.body}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "prepared-services-end-at-the-typed-door")), tc.want, tc.hits)
		})
	}
}

// A zero options value returned beside a non-nil error is not a launch
// request; a successful zero return and a populated value still need Launch.
func TestProcessLaunchOptionsErrorReturnIsNotExempt(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/exec/exec.go": execStub,
		"lycaon/internal/exec/opts.go": "package exec\n\nvar launch any\n\nfunc validate() error { return nil }\n\n" +
			"func invalid() (ExecOpts, error) {\n\tif err := validate(); err != nil {\n\t\treturn ExecOpts{}, err\n\t}\n\treturn ExecOpts{Launch: launch}, nil\n}\n\n" +
			"func success() (ExecOpts, error) { return ExecOpts{}, nil }\n\n" +
			"func unattributed() (ExecOpts, error) { return ExecOpts{Dir: \".\"}, validate() }\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "process-launches-use-the-typed-door"))), invariantstest.Violates, 2)
}

// An engine call made while depsMu is held is reported; one made from a
// snapshot after the unlock is not.
func TestRuntimeLockFiresOnlyWhileHeld(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/coordinator/runtime.go": "package coordinator\n\nimport \"sync\"\n\ntype stub struct{}\n\nfunc (*stub) Call() {}\n\n" +
			"type Runtime struct {\n\tdepsMu    sync.Mutex\n\tassembler *stub\n\tkicks     *stub\n\tboard     *stub\n\tloop      *stub\n}\n\n" +
			"func (rt *Runtime) Bad() {\n\trt.depsMu.Lock()\n\tdefer rt.depsMu.Unlock()\n\trt.assembler.Call()\n}\n\n" +
			"func (r *Runtime) Good() {\n\tr.depsMu.Lock()\n\ta := r.assembler\n\tr.depsMu.Unlock()\n\ta.Call()\n}\n",
	}
	res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "runtime-methods-release-deps-mu-before-engine-calls"))
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	if !strings.Contains(res.Violations[0].Message, "Bad") {
		t.Fatalf("flagged the wrong method: %v", res.Violations)
	}
}

// A direct field read fails. The same method may use the accessor.
func TestLoopAdmissionDepsReadThroughAccessor(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"loop-admission-deps-read-through-accessor", "internal/coordinator/loopwake/admission.go",
		`package loopwake
import "sync"
type Admission struct {
 depsMu sync.RWMutex
 deps int
}
func (l *Admission) setDeps(d int) { l.depsMu.Lock(); l.deps = d; l.depsMu.Unlock() }
func (l *Admission) loopDeps() int { l.depsMu.RLock(); defer l.depsMu.RUnlock(); return l.deps }
func (l *Admission) probe() int { return l.$ }
`, "deps", "loopDeps()", 9, nil,
	}
	tc.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":(*Admission).probe")
}

const changeTokenAPI = "package sourcesnapshot\nfunc ChangeToken() string { return \"\" }\n"

// Only a worktree generation proves watch freshness. An editor replica
// epoch, telemetry counter or pointer presence check says nothing about it.
func TestEpochComparisonDistinguishesPresenceFromFreshness(t *testing.T) {
	t.Parallel()
	const file = "internal/probe/probe.go"
	const watchAPI = "package repochange\ntype Epoch struct{ Value uint64 }\nfunc CurrentEpoch() Epoch { return Epoch{} }\nfunc EpochCurrent(Epoch) bool { return true }\nfunc Coverage() bool { return true }\nfunc DirWatched() bool { return true }\n"
	const imports = "package probe\nimport watch \"github.com/lycaon/lycaon/internal/repochange\"\n"
	const source = imports +
		"type editor struct { epoch int }\n" +
		"type covered struct{}\n" +
		"func (covered) check() bool { return watch.Coverage() }\n" +
		"type uncovered struct{}\n" +
		"func (uncovered) check() bool { return true }\n" +
		"func probe(epoch, observed watch.Epoch, ptr *watch.Epoch, state, captured editor) bool { return $ }\n"
	for _, tc := range []struct{ seed, control string }{
		{"epoch == observed", "ptr != nil"},
		{"observed != epoch", "nil == ptr"},
		{"(epoch) == (observed)", "(ptr) != (nil)"},
		{"epoch == observed", "state.epoch != captured.epoch"},
		{"epoch.Value == observed.Value", "watch.DirWatched() && epoch.Value == observed.Value"},
		{"watch.EpochCurrent(observed)", "watch.Coverage() && watch.EpochCurrent(observed)"},
		{"uncovered{}.check() && epoch == observed", "covered{}.check() && epoch == observed"},
		{"func() bool { a, b := epoch.Value, observed.Value; return a == b }()", "func() bool { a, b := state.epoch, captured.epoch; return a == b }()"},
		{"observed == watch.CurrentEpoch()", "watch.DirWatched() && observed == watch.CurrentEpoch()"},
	} {
		test := argumentCase{
			"epoch-fast-paths-consult-watch-coverage", file, source,
			tc.seed, tc.control, 8, map[string]string{
				"lycaon/internal/repochange/notify.go":    watchAPI,
				"lycaon/internal/sourcesnapshot/token.go": changeTokenAPI,
			},
		}
		test.run(t, tc.seed+" versus "+tc.control)
	}
	t.Run("unknown operand type", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/repochange/notify.go":    watchAPI,
			"lycaon/internal/sourcesnapshot/token.go": changeTokenAPI,
			"lycaon/" + file:                          strings.Replace(source, "$", "missing == observed", 1),
		}
		rule := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "epoch-fast-paths-consult-watch-coverage"))
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Fails, 0)
	})
}

// A token stays a token in a field, and in a row read back from the column it
// was saved to.
func TestInventoryTokenNeedsWatchTrust(t *testing.T) {
	t.Parallel()
	const head = "package probe\nimport (\"github.com/lycaon/lycaon/internal/db\"; snapshot \"github.com/lycaon/lycaon/internal/sourcesnapshot\")\n"
	for name, body := range map[string]string{
		"compared with the current token": "type state struct{ Seen string }\nvar _ db.Row\nfunc probe(a state) bool { return a.Seen == snapshot.ChangeToken()$ }\n",
		"compared through fields":         "type state struct{ Seen string }; func capture() (s state, _ db.Row) { s.Seen = snapshot.ChangeToken(); return }\n\nfunc probe(a, b state) bool { return a.Seen == b.Seen$ }\n",
		"compared as maps":                "import (\"maps\"; watch \"github.com/lycaon/lycaon/internal/repochange\")\nvar _ db.Row; var _ = snapshot.ChangeToken\nfunc probe(a, b map[string]watch.Epoch) bool { return maps.Equal(a, b)$ }\n",
		"compared by a switch":            "import watch \"github.com/lycaon/lycaon/internal/repochange\"\nvar _ db.Row; var _ = snapshot.ChangeToken\nfunc probe(a, b watch.Epoch) bool { switch a { case b: return true$ }; return false }\n",
		"compared inside a struct":        "import watch \"github.com/lycaon/lycaon/internal/repochange\"\ntype state struct{ Seen watch.Epoch }; var _ db.Row; var _ = snapshot.ChangeToken\nfunc probe(a, b state) bool { return a == b$ }\n",
		"compared after storage":          "func save() db.SaveParams { return db.SaveParams{Seen: snapshot.ChangeToken()} }\n\nfunc probe(a, b db.Row) bool { return a.Seen == b.Seen$ }\n",
	} {
		tc := argumentCase{
			"epoch-fast-paths-consult-watch-coverage", "internal/probe/probe.go", head + body,
			"", " && snapshot.ChangeTokenTrusted()", 5, map[string]string{
				"lycaon/internal/repochange/notify.go":    "package repochange\ntype Epoch struct{}\nfunc EpochCurrent(Epoch) bool { return true }\nfunc Coverage() bool { return true }\nfunc DirWatched() bool { return true }\n",
				"lycaon/internal/sourcesnapshot/store.go": "package sourcesnapshot\nimport watch \"github.com/lycaon/lycaon/internal/repochange\"\nfunc ChangeToken() string { return \"stored\" }\nfunc ChangeTokenTrusted() bool { return watch.Coverage() }\n",
				"lycaon/internal/db/rows.go":              "package db\ntype SaveParams struct{ Seen string `json:\"seen\"` }\ntype Row struct{ Seen string `json:\"seen\"` }\n",
			},
		}
		tc.run(t, name)
	}
}

// Files another platform builds have no types here, but their epoch checks
// still need watch coverage.
func TestUnbuiltFilesNeedWatchTrust(t *testing.T) {
	t.Parallel()
	support := map[string]string{
		"lycaon/internal/repochange/notify.go":    "package repochange\n\ntype Epoch struct{}\n\nfunc CurrentEpoch() bool { return true }\nfunc EpochCurrent() bool { return true }\nfunc Coverage() bool { return true }\nfunc DirWatched() bool { return true }\n",
		"lycaon/internal/sourcesnapshot/token.go": changeTokenAPI,
	}
	const key = "internal/probe/probe.go:watcher.probe"
	const head = "//go:build plan9\n\npackage probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\ntype watcher struct{}\n\n"
	for name, tc := range map[string]argumentCase{
		"method": {
			"epoch-fast-paths-consult-watch-coverage", "internal/probe/probe.go",
			head + "func (watcher) covered() bool { return repochange.$() }\nfunc probe() {}\nfunc (w watcher) probe(epoch, seen int) bool { return w.covered() && epoch == seen }\n",
			"CurrentEpoch", "Coverage", 11, support,
		},
		// A local that shares the package's name is not the watch check.
		"local variable": {
			"epoch-fast-paths-consult-watch-coverage", "internal/probe/probe.go",
			head + "var _ = repochange.CurrentEpoch\nfunc (watcher) probe($ interface{ Coverage() bool }, epoch, seen int) bool { return repochange.Coverage() && epoch == seen }\n",
			"repochange", "other", 10, support,
		},
		// The package is still meant before a local of that name is declared.
		"later local variable": {
			"epoch-fast-paths-consult-watch-coverage", "internal/probe/probe.go",
			head + "func (watcher) probe(epoch, seen int) bool {\n\tcovered := repochange.$()\n\trepochange := epoch\n\treturn covered && repochange == seen && epoch == seen\n}\n",
			"CurrentEpoch", "Coverage", 12, support,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.checkKey(t, forbiddencalls.Family, key)
		})
	}
}

// An unrelated receiver method in an unimported package must never satisfy
// watch-coverage consultation for a time.Time comparison, regardless of how
// many unrelated packages declare that method name. Genuine same-package and
// imported cross-package coverage delegation still pass.
func TestEpochCoverageCallResolutionIgnoresUnimportedMethods(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "epoch-fast-paths-consult-watch-coverage"))
	base := map[string]string{
		"lycaon/internal/repochange/notify.go":    "package repochange\n\ntype Epoch struct{}\n\nfunc EpochCurrent(root string, epoch any) bool { return false }\nfunc Coverage(root string) bool { return false }\nfunc DirWatched(root string) bool { return false }\n",
		"lycaon/internal/sourcesnapshot/token.go": changeTokenAPI,
		"lycaon/internal/hooks/hooks.go": "package hooks\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
			"type Service struct{}\n\nfunc (*Service) After() { _ = repochange.Coverage(\"\") }\n",
		"lycaon/internal/guard/guard.go": "package guard\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
			"func Check(root string) bool { return repochange.Coverage(root) }\n\n" +
			"type Checker struct{}\n\nfunc (*Checker) Verify(root string) bool { return repochange.Coverage(root) }\n",
	}
	timeProbe := map[string]string{
		"lycaon/internal/probe/probe.go": "package probe\n\nimport (\n\t\"time\"\n\n\t\"github.com/lycaon/lycaon/internal/repochange\"\n)\n\n" +
			"func stale(root string, epoch any, deadline, now time.Time) bool {\n\tif deadline.After(now) {\n\t\treturn repochange.EpochCurrent(root, epoch)\n\t}\n\treturn false\n}\n",
	}
	for name, tc := range map[string]struct {
		extra map[string]string
		want  invariantstest.Outcome
	}{
		"time.After with single unrelated After": {
			extra: timeProbe,
			want:  invariantstest.Violates,
		},
		"time.After with two unrelated Afters": {
			extra: invariantstest.With(timeProbe, map[string]string{
				"lycaon/internal/listener/listener.go": "package listener\n\ntype Listener struct{}\n\nfunc (*Listener) After() {}\n",
			}),
			want: invariantstest.Violates,
		},
		"time.After while importing unrelated After package": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport (\n\t\"time\"\n\n\t\"github.com/lycaon/lycaon/internal/hooks\"\n\t\"github.com/lycaon/lycaon/internal/repochange\"\n)\n\n" +
					"var _ *hooks.Service\n\n" +
					"func stale(root string, epoch any, deadline, now time.Time) bool {\n\tif deadline.After(now) {\n\t\treturn repochange.EpochCurrent(root, epoch)\n\t}\n\treturn false\n}\n",
			},
			want: invariantstest.Violates,
		},
		"same-package unrelated receiver sharing method name": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"type coveredSvc struct{}\n\nfunc (*coveredSvc) After(root string) bool { return repochange.Coverage(root) }\n\n" +
					"type clockLike struct{}\n\nfunc (*clockLike) After(root string) bool { return root != \"\" }\n\n" +
					"func stale(c *clockLike, root string, epoch any) bool {\n\tif c.After(root) {\n\t\treturn repochange.EpochCurrent(root, epoch)\n\t}\n\treturn false\n}\n",
			},
			want: invariantstest.Violates,
		},
		"same-package helper delegation": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"func covered(root string) bool { return repochange.Coverage(root) }\n\n" +
					"func fresh(root string, epoch any) bool { return covered(root) && repochange.EpochCurrent(root, epoch) }\n",
			},
			want: invariantstest.Passes,
		},
		"same-package receiver method delegation": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"type svc struct{}\n\nfunc (*svc) covered(root string) bool { return repochange.Coverage(root) }\n\n" +
					"func (s *svc) fresh(root string, epoch any) bool { return s.covered(root) && repochange.EpochCurrent(root, epoch) }\n",
			},
			want: invariantstest.Passes,
		},
		"platform file with unrelated shadow and imported guard": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n",
				"lycaon/internal/probe/optional.go": `//go:build optional

package probe

import (
	"strings"

	"github.com/lycaon/lycaon/internal/guard"
	"github.com/lycaon/lycaon/internal/repochange"
)

func fresh(root string, epoch any) bool {
	root = strings.TrimSpace(root)
	if strings := len(root); strings == 0 {
		return false
	}
	return guard.Check(root) && repochange.EpochCurrent(root, epoch)
}
`,
			},
			want: invariantstest.Passes,
		},
		"platform file with shadowed guard": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n",
				"lycaon/internal/probe/optional.go": `//go:build optional

package probe

import (
	"github.com/lycaon/lycaon/internal/guard"
	"github.com/lycaon/lycaon/internal/repochange"
)

func fresh(root string, epoch any) bool {
	guard := struct{ Check func(string) bool }{guard.Check}
	return guard.Check(root) && repochange.EpochCurrent(root, epoch)
}
`,
			},
			want: invariantstest.Violates,
		},
		"imported package function delegation": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/guard\"\n\t\"github.com/lycaon/lycaon/internal/repochange\"\n)\n\n" +
					"func fresh(root string, epoch any) bool { return guard.Check(root) && repochange.EpochCurrent(root, epoch) }\n",
			},
			want: invariantstest.Passes,
		},
		"imported package method delegation": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/guard\"\n\t\"github.com/lycaon/lycaon/internal/repochange\"\n)\n\n" +
					"func fresh(g *guard.Checker, root string, epoch any) bool { return g.Verify(root) && repochange.EpochCurrent(root, epoch) }\n",
			},
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := invariantstest.With(base, tc.extra)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 1)
		})
	}
}

// pongoStub stands in for the template module: the render methods of
// *Template are what the ceiling rule derives and watches.
var pongoStub = map[string]string{
	"lycaon/pongostub/go.mod": "module github.com/flosch/pongo2/v6\n\ngo 1.26\n",
	"lycaon/pongostub/pongo.go": "package pongo2\n\ntype Template struct{}\ntype TemplateSet struct{}\n\n" +
		"func (*Template) Execute(map[string]any) (string, error) { return \"\", nil }\n" +
		"func (*Template) ExecuteBlocks(map[string]any, []string) (map[string]string, error) { return nil, nil }\n" +
		"func (*TemplateSet) BanTag(string) error { return nil }\n" +
		"func (*TemplateSet) FromCache(string) (*Template, error) { return nil, nil }\n" +
		"func NewSet(string, any) *TemplateSet { return nil }\n" +
		"func FromString(string) (*Template, error) { return nil, nil }\n" +
		"func SetAutoescape(bool) {}\n" +
		"func RenderTemplateString(string, map[string]any) (string, error) { return \"\", nil }\n" +
		"func ReplaceTag(string, any) error { return nil }\n" +
		"func MustNewLocalFileSystemLoader(string) any { return nil }\n",
	"lycaon/go.mod": invariantstest.FixtureModule + "\nrequire github.com/flosch/pongo2/v6 v6.0.0\n\nreplace github.com/flosch/pongo2/v6 => ./pongostub\n",
	"lycaon/internal/pongoplain/plain.go": "package pongoplain\n\nimport \"github.com/flosch/pongo2/v6\"\n\n" +
		"func Compile(string) (*pongo2.Template, error) { return nil, nil }\n" +
		"func Execute(any, *pongo2.Template, map[string]any) (string, error) { return \"\", nil }\n",
}

// Each route around the template ceiling is caught once; the ceiling's own
// package, pass-through bodies, bounded execution and set methods are clean.
func TestPongoCeilingCatchesEachRoute(t *testing.T) {
	t.Parallel()
	const pongoImport = "import pongo2 \"github.com/flosch/pongo2/v6\"\n"
	const plainImport = "import (\n\t\"fmt\"\n\n\t\"github.com/lycaon/lycaon/internal/pongoplain\"\n)\n"
	const mixedImport = "import (\n\t\"github.com/flosch/pongo2/v6\"\n\n\t\"github.com/lycaon/lycaon/internal/pongoplain\"\n)\n"
	for name, tc := range map[string]struct {
		path, src string
		want      invariantstest.Outcome
	}{
		"set built outside pongoplain": {src: pongoImport + "func f(l any) { set := pongo2.NewSet(\"x\", l); _ = set }\n", want: invariantstest.Violates},
		"parsed on the default set":    {src: pongoImport + "func f(b string) { _, _ = pongo2.FromString(b) }\n", want: invariantstest.Violates},
		"autoescape reset elsewhere":   {src: pongoImport + "func f() { pongo2.SetAutoescape(true) }\n", want: invariantstest.Violates},
		"default-set render shortcut":  {src: pongoImport + "func f(b string) { _, _ = pongo2.RenderTemplateString(b, nil) }\n", want: invariantstest.Violates},
		"template executed directly":   {src: pongoImport + "func f(t *pongo2.Template) { _, _ = t.Execute(nil) }\n", want: invariantstest.Violates},
		"blocks executed directly":     {src: pongoImport + "func f(t *pongo2.Template) { _, _ = t.ExecuteBlocks(nil, nil) }\n", want: invariantstest.Violates},
		"tag replaced":                 {src: pongoImport + "func f() { _ = pongo2.ReplaceTag(\"include\", nil) }\n", want: invariantstest.Violates},
		"loader built outside":         {src: pongoImport + "func f() { _ = pongo2.MustNewLocalFileSystemLoader(\"/tmp\") }\n", want: invariantstest.Violates},
		"ceiling re-opened":            {src: pongoImport + "func f(set *pongo2.TemplateSet) { set.BanTag(\"include\") }\n", want: invariantstest.Violates},
		"aliased import":               {src: "import p2 \"github.com/flosch/pongo2/v6\"\n" + "func f(l any) { set := p2.NewSet(\"x\", l); _ = set }\n", want: invariantstest.Violates},
		"dot import":                   {src: "import . \"github.com/flosch/pongo2/v6\"\n" + "func f(l any) { set := NewSet(\"x\", l); _ = set }\n", want: invariantstest.Violates},
		"source concatenated":          {src: plainImport + "func f(when string) { _, _ = pongoplain.Compile(\"{% if \" + when + \" %}1{% endif %}\"); _ = fmt.Sprint() }\n", want: invariantstest.Violates},
		"source formatted":             {src: plainImport + "func f(when string) { _, _ = pongoplain.Compile(fmt.Sprintf(\"{%% if %s %%}1{%% endif %%}\", when)) }\n", want: invariantstest.Violates},
		"the ceiling builds sets": {
			path: "lycaon/internal/pongoplain/pongoplain.go",
			src:  pongoImport + "func NewSet(l any) { set := pongo2.NewSet(\"x\", l); _ = set }\n", want: invariantstest.Passes,
		},
		"a second set constructor in the adapter": {
			path: "lycaon/internal/pongoplain/sets.go",
			src:  pongoImport + "func f(l any) { set := pongo2.NewSet(\"x\", l); _ = set }\n", want: invariantstest.Violates,
		},
		"authored body passed through": {src: plainImport + "func f(body string) { _, _ = pongoplain.Compile(body); _ = fmt.Sprint() }\n", want: invariantstest.Passes},
		"bounded execution":            {src: mixedImport + "func f(t *pongo2.Template) { _, _ = pongoplain.Execute(nil, t, nil) }\n", want: invariantstest.Passes},
		"set method":                   {src: pongoImport + "func f(set *pongo2.TemplateSet, ref string) { _, _ = set.FromCache(ref) }\n", want: invariantstest.Passes},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := tc.path
			pkg := "pongoplain"
			if path == "" {
				path, pkg = "lycaon/internal/p/p.go", "p"
			}
			files := invariantstest.With(pongoStub, map[string]string{path: "package " + pkg + "\n\n" + tc.src})
			rule := invariantstest.Rule(t, forbiddencalls.Family, "pongo-templates-carry-the-host-ceiling")
			fixture := invariantstest.Bare(rule)
			if tc.path != "" && tc.want == invariantstest.Passes {
				for _, e := range rule.Exempt {
					if e.Key == "internal/pongoplain/pongoplain.go:NewSet:NewSet" {
						fixture.Exempt = append(fixture.Exempt, e)
					}
				}
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), fixture)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.path != "" && tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/pongoplain/sets.go", 4, 31, invariants.ID{Call: "check", Finding: "violation", Key: "internal/pongoplain/sets.go:f:NewSet"})
			}
		})
	}
}

// Only the broker relay's exact Send arguments and the supervisor's exact
// stream assignment hand os.Stdout to a child.
func TestChildStdoutForwardingIsExact(t *testing.T) {
	t.Parallel()
	const relay = `func runBrokerRelay() { launchbroker.Send(broker, request, os.Stdin, os.Stdout, os.Stderr, files...) }`
	const supervisor = `func (t supervisorTarget) command() { cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr }`
	for _, tc := range []struct {
		name, path, source string
		allowed, blocked   int
	}{
		{"relay", "internal/exec/relay_linux.go", relay, 1, 0},
		{"supervisor", "internal/exec/supervisor_linux.go", supervisor, 1, 0},
		{"other path", "internal/exec/other.go", relay, 0, 1},
		{"other function", "internal/exec/relay_linux.go", `func serve() { launchbroker.Send(broker, request, os.Stdin, os.Stdout, os.Stderr, files...) }`, 0, 1},
		{"other receiver", "internal/exec/supervisor_linux.go", `func (t other) command() { cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr }`, 0, 1},
		{"wrong broker call", "internal/exec/relay_linux.go", `func runBrokerRelay() { other.Send(broker, request, os.Stdin, os.Stdout, os.Stderr, files...) }`, 0, 1},
		{"wrong stream slot", "internal/exec/relay_linux.go", `func runBrokerRelay() { launchbroker.Send(broker, request, os.Stdout, os.Stdin, os.Stderr, files...) }`, 0, 1},
		{"stdout write", "internal/exec/relay_linux.go", relay + `; func serve() { os.Stdout.Write(data) }`, 1, 1},
		{"write inside relay", "internal/exec/relay_linux.go", `func runBrokerRelay() { launchbroker.Send(broker, request, os.Stdin, os.Stdout, os.Stderr, files...); os.Stdout.Write(data) }`, 1, 1},
		{"supervisor logging", "internal/exec/supervisor_linux.go", supervisor + `; func serve() { fmt.Fprintln(os.Stdout, "bad") }`, 1, 1},
		{"wrong assignment", "internal/exec/supervisor_linux.go", `func (t supervisorTarget) command() { other.Stdin, other.Stdout, other.Stderr = os.Stdin, os.Stdout, os.Stderr }`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", "package fixture\n"+tc.source, 0)
			contractcheck.FailErr(t, "parse Go source file", err)
			allowed := forbiddencalls.ChildStdoutForwarding(tc.path, file)
			blocked := 0
			ast.Inspect(file, func(node ast.Node) bool {
				if sel, ok := node.(*ast.SelectorExpr); ok && forbiddencalls.StdoutSelector(sel, "os", "Stdout") && !allowed[sel] {
					blocked++
				}
				return true
			})
			if len(allowed) != tc.allowed || blocked != tc.blocked {
				t.Fatalf("allowed=%d blocked=%d, want %d/%d", len(allowed), blocked, tc.allowed, tc.blocked)
			}
		})
	}
}

// Evidence records carry observed handles or gate outcomes; a manifest
// record that shares the name is another domain.
func TestRuntimeEvidenceRecordClassification(t *testing.T) {
	t.Parallel()
	for source, evidence := range map[string]bool{
		"package drafts; type Record struct {SessionID, WorkflowID, ManifestYAML string}": false,
		"package evidence; type Record struct {Handle, GateType string}":                  true,
		"package shadow; type Record struct {Handle string}":                              true,
		"package shadow; type Record struct {GateType string}":                            true,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", source, 0)
		contractcheck.FailErr(t, "parse Go source file", err)
		spec := file.Decls[0].(*ast.GenDecl).Specs[0].(*ast.TypeSpec)
		if got := forbiddencalls.RuntimeEvidenceRecord(spec); got != evidence {
			t.Fatalf("classification = %v, want %v for %s", got, evidence, source)
		}
	}
}

// Negative control: shared Portable Python packages (pythonruntime,
// portablepython) are platform consumers; direct runtime.GOOS/GOARCH checks,
// platform build constraints, or platform-suffixed files inside them must be
// caught by command-environment-platform-code-lives-in-adapters.
func TestPortablePythonPlatformAdapterBoundaryNegativeControl(t *testing.T) {
	t.Parallel()
	r := invariantstest.Rule(t, forbiddencalls.Family, "command-environment-platform-code-lives-in-adapters")
	cleanTree := map[string]string{
		"lycaon/internal/app/localmodels/startup.go":       "package localmodels\n",
		"lycaon/internal/browser/keyboard.go":              "package browser\n",
		"lycaon/internal/logview/view.go":                  "package logview\n",
		"lycaon/internal/projectroot/roots.go":             "package projectroot\n",
		"lycaon/internal/commandsurface/surface.go":        "package commandsurface\n",
		"lycaon/internal/commandprogram/program.go":        "package commandprogram\n",
		"lycaon/internal/extpacks/install.go":              "package extpacks\n",
		"lycaon/internal/portablepython/service.go":        "package portablepython\n",
		"lycaon/internal/pythonruntime/runtime.go":         "package pythonruntime\n",
		"lycaon/internal/scan/drivers/library/scanners.go": "package library\n",
		"lycaon/internal/tools/tool.go":                    "package tools\n",
		"lycaon/internal/toolhost/host.go":                 "package toolhost\n",
		"lycaon/internal/pythonnative/facts_darwin.go":     "//go:build darwin\n\npackage pythonnative\n\nimport \"runtime\"\n\nfunc OS() string { return runtime.GOOS }\n",
	}

	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, cleanTree), r), invariantstest.Passes, 0)

	cases := map[string]map[string]string{
		"runtime.GOOS in pythonruntime": {
			"lycaon/internal/pythonruntime/bad.go": "package pythonruntime\n\nimport \"runtime\"\n\nfunc bad() string { return runtime.GOOS }\n",
		},
		"runtime.GOOS in portablepython": {
			"lycaon/internal/portablepython/bad.go": "package portablepython\n\nimport \"runtime\"\n\nfunc bad() string { return runtime.GOOS }\n",
		},
		"platform build tag in pythonruntime": {
			"lycaon/internal/pythonruntime/bad_tag.go": "//go:build darwin\n\npackage pythonruntime\n",
		},
		"platform filename suffix in portablepython": {
			"lycaon/internal/portablepython/bad_linux.go": "package portablepython\n",
		},
		"hardcoded target OS comparison in pythonruntime": {
			"lycaon/internal/pythonruntime/bad_target.go": "package pythonruntime\n\nfunc requiresSigning(goos string) bool { return goos == \"darwin\" }\n",
		},
		"hardcoded target OS switch in pythonruntime": {
			"lycaon/internal/pythonruntime/bad_switch.go": "package pythonruntime\n\nfunc libExt(goos string) string {\n\tswitch goos {\n\tcase \"darwin\":\n\t\treturn \".dylib\"\n\tdefault:\n\t\treturn \".so\"\n\t}\n}\n",
		},
		"runtime.GOOS in browser": {
			"lycaon/internal/browser/bad.go": "package browser\n\nimport \"runtime\"\n\nfunc bad() string { return runtime.GOOS }\n",
		},
		"hardcoded target OS comparison in portablepython": {
			"lycaon/internal/portablepython/bad_target.go": "package portablepython\n\nfunc isLinux(osName string) bool { return osName == \"linux\" }\n",
		},
	}
	for name, override := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(cleanTree, override)), r)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
		})
	}
}

// An action may leave out the project and its folder together, never the folder
// alone.
func TestAnActionNamesItsProjectWithTheFolder(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "an-action-names-its-project-with-the-folder")
	const hitl = "package hitl\n\ntype ActionScope struct {\n\tProjectID  string\n\tProjectDir string\n\tSessionID  string\n}\n"
	for fields, want := range map[string]invariantstest.Outcome{
		`SessionID: "s"`: invariantstest.Passes,
		`ProjectID: "p", ProjectDir: "/p", SessionID: "s"`: invariantstest.Passes,
		`ProjectID: "p", SessionID: "s"`:                   invariantstest.Violates,
	} {
		for _, place := range []struct {
			name, file string
			line       int
			files      map[string]string
		}{
			{"in its package", "internal/hitl/scope.go", 9, map[string]string{
				"lycaon/internal/hitl/scope.go": hitl + "\nvar scope = ActionScope{" + fields + "}\n",
			}},
			{"elsewhere", "internal/records/reach.go", 5, map[string]string{
				"lycaon/internal/hitl/scope.go":    hitl,
				"lycaon/internal/records/reach.go": "package records\n\nimport \"github.com/lycaon/lycaon/internal/hitl\"\n\nvar scope = hitl.ActionScope{" + fields + "}\n",
			}},
		} {
			t.Run(place.name+"/"+fields, func(t *testing.T) {
				t.Parallel()
				result := invariants.Evaluate(invariantstest.Fixture(t, place.files), rule)
				if want == invariantstest.Violates {
					invariantstest.Expect(t, result, want, 1)
					invariantstest.ExpectSite(t, result.Violations, "lycaon/"+place.file, place.line, 13, invariants.ID{Call: "check", Finding: "violation", Key: place.file + ":<package>"})
					return
				}
				invariantstest.Expect(t, result, want, 0)
			})
		}
	}
}

func TestACommandNamesTheFolderItWorksIn(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "a-command-names-the-folder-it-works-in")
	for literal, want := range map[string]invariantstest.Outcome{
		`hostcmd.Request{ProjectDir: "/p", RootID: "r"}`: invariantstest.Passes,
		`hostcmd.Request{}`:                 invariantstest.Passes,
		`hostcmd.Request{ProjectDir: "/p"}`: invariantstest.Violates,
		`bgprocess.ProgramJobSpec{SessionID: "s", Folder: bgprocess.Folder{}}`: invariantstest.Passes,
		`bgprocess.ProgramJobSpec{SessionID: "s"}`:                             invariantstest.Violates,
	} {
		t.Run(literal, func(t *testing.T) {
			t.Parallel()
			pkg := literal[:strings.Index(literal, ".")]
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/hostcmd/runner.go":        "package hostcmd\n\ntype Request struct {\n\tProjectDir string\n\tRootID string\n}\n",
				"lycaon/internal/bgprocess/program_job.go": "package bgprocess\n\ntype Folder struct{}\n\ntype ProgramJobSpec struct {\n\tSessionID string\n\tFolder Folder\n}\n",
				"lycaon/internal/tools/start.go":           "package tools\n\nimport \"github.com/lycaon/lycaon/internal/" + pkg + "\"\n\nvar started = " + literal + "\n",
			}), rule)
			if want == invariantstest.Violates {
				invariantstest.Expect(t, result, want, 1)
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/tools/start.go", 5, 15, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/start.go:<package>"})
				return
			}
			invariantstest.Expect(t, result, want, 0)
		})
	}
}

func TestCatalogSQLiteAdmissionInvariant(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "catalog-sqlite-opens-use-admission")
	for _, tc := range []struct {
		source string
		want   invariantstest.Outcome
	}{
		{"package sourcecatalog\n", invariantstest.Passes},
		{"package sourcecatalog\nimport alias \"database/sql\"\nvar bypass = alias.OpenDB\n", invariantstest.Violates},
	} {
		files := map[string]string{"lycaon/internal/db/open.go": "package db\nfunc OpenCatalog(){}\n", "lycaon/internal/sourcecatalog/store.go": tc.source}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 0)
	}
}

func TestPreOpenDescriptorAdmissionOrdering(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "descriptor-open-after-admission-StartPTY")
	for _, tc := range []struct {
		body string
		want invariantstest.Outcome
	}{
		{"pipelineLease(); newRunGuard()", invariantstest.Passes},
		{"newRunGuard(); pipelineLease()", invariantstest.Violates},
		{"open:=newRunGuard; open(); pipelineLease()", invariantstest.Violates},
	} {
		files := map[string]string{"lycaon/internal/exec/pty.go": "package exec\nfunc pipelineLease(){}\nfunc newRunGuard(){}\nfunc StartPTY(){" + tc.body + "}\n"}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 0)
	}
}

func TestProducerConsumersConstantPurpose(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "producer-consumers-name-registered-producers")
	baseModelcall := "package modelcall\n\n" +
		"type SessionProducerKind string\n\n" +
		"const (\n" +
		"\tProducerMain    SessionProducerKind = \"main\"\n" +
		"\tProducerRefresh SessionProducerKind = \"refresh\"\n" +
		")\n\n" +
		"const DispatchPurposeRefresh = \"refresh\"\n\n" +
		"type SessionProducerSpec struct {\n\tKind SessionProducerKind\n\tPurpose string\n}\n\n" +
		"type RequestDebug struct {\n\tProducerKind SessionProducerKind\n\tPurpose string\n}\n\n"
	baseFiles := map[string]string{
		"lycaon/internal/llm/summarizer.go": "package llm\n\nimport \"github.com/lycaon/lycaon/internal/llm/modelcall\"\n\n" +
			"type RegistrySummarizer struct {\n\tProducerKind modelcall.SessionProducerKind\n\tPurpose string\n}\n",
		"lycaon/internal/llm/modelcall/producer_kind.go": baseModelcall +
			"var registeredSessionProducers = []SessionProducerSpec{\n" +
			"\t{Kind: ProducerMain, Purpose: \"\"},\n" +
			"\t{Kind: ProducerRefresh, Purpose: DispatchPurposeRefresh},\n" +
			"}\n",
		"lycaon/internal/caller/use.go": "package caller\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/llm\"\n\t\"github.com/lycaon/lycaon/internal/llm/modelcall\"\n)\n\n" +
			"var (\n" +
			"\t_ = modelcall.RequestDebug{ProducerKind: modelcall.ProducerMain, Purpose: \"\"}\n" +
			"\t_ = modelcall.RequestDebug{ProducerKind: modelcall.ProducerRefresh, Purpose: modelcall.DispatchPurposeRefresh}\n" +
			"\t_ = llm.RegistrySummarizer{Purpose: modelcall.DispatchPurposeRefresh}\n" +
			")\n",
	}

	for name, tc := range map[string]struct {
		override  map[string]string
		want      invariantstest.Outcome
		wantCount int
	}{
		"constant and empty purposes pass": {
			want: invariantstest.Passes,
		},
		"missing registry purpose rejected": {
			override: map[string]string{
				"lycaon/internal/llm/modelcall/producer_kind.go": baseModelcall +
					"var registeredSessionProducers = []SessionProducerSpec{\n" +
					"\t{Kind: ProducerMain},\n" +
					"\t{Kind: ProducerRefresh, Purpose: DispatchPurposeRefresh},\n" +
					"}\n",
			},
			want:      invariantstest.Violates,
			wantCount: 2, // missing purpose in registry + unregistered ProducerMain at consumer
		},
		"nonconstant registry purpose rejected": {
			override: map[string]string{
				"lycaon/internal/llm/modelcall/producer_kind.go": baseModelcall +
					"var dynamicPurpose = \"refresh\"\n" +
					"var registeredSessionProducers = []SessionProducerSpec{\n" +
					"\t{Kind: ProducerMain, Purpose: \"\"},\n" +
					"\t{Kind: ProducerRefresh, Purpose: dynamicPurpose},\n" +
					"}\n",
			},
			want:      invariantstest.Violates,
			wantCount: 3, // nonconstant registry purpose + unregistered ProducerRefresh + unregistered summarizer purpose
		},
		"mismatched constant purpose at consumer rejected": {
			override: map[string]string{
				"lycaon/internal/caller/use.go": "package caller\n\nimport \"github.com/lycaon/lycaon/internal/llm/modelcall\"\n\n" +
					"const wrongPurpose = \"other\"\n" +
					"var _ = modelcall.RequestDebug{ProducerKind: modelcall.ProducerRefresh, Purpose: wrongPurpose}\n",
			},
			want:      invariantstest.Violates,
			wantCount: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := baseFiles
			if tc.override != nil {
				files = invariantstest.With(baseFiles, tc.override)
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, tc.want, tc.wantCount)
			if tc.wantCount == 1 {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/caller/use.go", 6, 9, invariants.ID{Call: "check", Finding: "violation", Key: "internal/caller/use.go:<package>"})
			}
		})
	}
}

func TestEnvelopeOnlyToolsRejectNativeToolkitPathEscapeReject(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "envelope-only-tools-use-safecmd")
	base := map[string]string{
		"lycaon/internal/confine/confine.go":              "package confine\nfunc DefaultConfinement() {}\n",
		"lycaon/internal/tools/projectpaths/paths.go":     "package projectpaths\nfunc ResolveRead() {}\n",
		"lycaon/internal/tools/safecmd/safecmd.go":        "package safecmd\n",
		"lycaon/internal/tools/native/toolkit/toolkit.go": "package toolkit\n\nfunc PathEscapeReject() {}\n",
		"lycaon/internal/tools/native/jq/decode.go":       "package jq\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)

	violating := invariantstest.With(base, map[string]string{
		"lycaon/internal/tools/native/jq/decode.go": "package jq\n\nimport \"github.com/lycaon/lycaon/internal/tools/native/toolkit\"\n\nfunc decode() { toolkit.PathEscapeReject() }\n",
	})
	res := invariants.Evaluate(invariantstest.Fixture(t, violating), rule)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/tools/native/jq/decode.go", 5, 25, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/native/jq/decode.go:decode"})
}

func TestExtensionHandlersSubmitOneIntent(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "extension-handlers-submit-one-intent")
	declared := "package extpacks\nfunc PrepareInstall() {}\nfunc AcquireIntentLocks() {}\nfunc RemoveMetaPack() {}\n" +
		"type EffectiveCatalog struct{}\nfunc (*EffectiveCatalog) WithOmitted() {}\nfunc (*EffectiveCatalog) HasLoaded() {}\n"
	for _, read := range rule.Exempt {
		declared += "func " + strings.TrimPrefix(read.Key, "extpacks.") + "() {}\n"
	}
	for name, tc := range map[string]struct{ call, bad, good string }{
		"function": {"extpacks.$()", "RemoveMetaPack", "ApplyMetaValidate"},
		"method":   {"c.$()", "WithOmitted", "HasLoaded"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			argumentCase{
				rule.Name, "internal/api/extensionadmin/extensions.go",
				"package extensionadmin\nimport \"github.com/lycaon/lycaon/internal/extpacks\"\nfunc probe(c *extpacks.EffectiveCatalog) { " + tc.call + " }\n",
				tc.bad, tc.good, 3, map[string]string{"lycaon/internal/extpacks/extpacks.go": declared},
			}.checkRule(t, rule, "internal/api/extensionadmin/extensions.go:probe")
		})
	}
}

func TestRestrictedFunctionValueUsesAreReported(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		rule  string
		files map[string]string
		file  string
		line  int
		fn    string
		bad   string
		good  string
	}{
		{
			name: "pongoplain.Compile value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/lycaon/lycaon/internal/pongoplain\"\n\nvar fn = pongoplain.Compile\n",
			}),
			file: "internal/p/p.go",
			line: 5,
			fn:   "<package>",
			bad:  "var fn = pongoplain.Compile",
			good: "var _, _ = pongoplain.Compile(\"body\")",
		},
		{
			name: "pongo2.FromString value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/flosch/pongo2/v6\"\n\nvar fn = pongo2.FromString\n",
			}),
			file: "internal/p/p.go",
			line: 5,
			fn:   "<package>:FromString",
			bad:  "var fn = pongo2.FromString",
			good: "var _ *pongo2.Template",
		},
		{
			name: "pongo2 Template.Execute value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/flosch/pongo2/v6\"\n\nfunc f(t *pongo2.Template) { _ = t.Execute }\n",
			}),
			file: "internal/p/p.go",
			line: 5,
			fn:   "f",
			bad:  "_ = t.Execute",
			good: "_ = t",
		},
		{
			name: "exec.HostLaunch value use",
			rule: "host-subprocess-inventory",
			files: map[string]string{
				"lycaon/internal/exec/exec.go":      "package exec\n\nfunc HostLaunch(subject string) {}\n",
				"lycaon/internal/fixture/launch.go": "package fixture\n\nimport \"github.com/lycaon/lycaon/internal/exec\"\n\nvar fn = exec.HostLaunch\n",
			},
			file: "internal/fixture/launch.go",
			line: 5,
			fn:   "<package>",
			bad:  "var fn = exec.HostLaunch",
			good: "func f(subject string) { exec.HostLaunch(subject) }",
		},
		{
			name: "exec.HostLaunch non-constant subject outside forwarder",
			rule: "host-subprocess-inventory",
			files: map[string]string{
				"lycaon/internal/exec/exec.go":      "package exec\n\nfunc HostLaunch(subject string) {}\n",
				"lycaon/internal/fixture/launch.go": "package fixture\n\nimport \"github.com/lycaon/lycaon/internal/exec\"\n\nvar subject string\nfunc f() { exec.HostLaunch(subject) }\n",
			},
			file: "internal/fixture/launch.go",
			line: 6,
			fn:   "f",
			bad:  "func f() { exec.HostLaunch(subject) }",
			good: "func f(subject string) { exec.HostLaunch(subject) }",
		},
		{
			name: "gitexec.Run value use",
			rule: "git-argv-keeps-caller-values-out-of-option-positions",
			files: map[string]string{
				"lycaon/internal/gitexec/run.go":  "package gitexec\n\nfunc Run(any, string, []string) {}\n",
				"lycaon/internal/gitargv/argv.go": "package gitargv\n\nconst EndOfOptions = \"--\"\n",
				"lycaon/internal/git/cmd.go":      "package git\n\nimport \"github.com/lycaon/lycaon/internal/gitexec\"\n\nfunc ok() { gitexec.Run(nil, \".\", []string{\"status\"}) }\nvar fn = gitexec.Run\n",
			},
			file: "internal/git/cmd.go",
			line: 6,
			fn:   "<package>",
			bad:  "var fn = gitexec.Run",
			good: "var fn = ok",
		},
		{
			name: "trust-chain os function value use",
			rule: "trust-chain-has-closed-inputs",
			files: map[string]string{
				"lycaon/internal/confine/confine.go": "package confine\n\nimport \"os\"\n\nfunc CommandWithLaunchMark() { _ = os.ReadFile }\nfunc runHelper() {}\n",
			},
			file: "internal/confine/confine.go",
			line: 5,
			fn:   "CommandWithLaunchMark",
			bad:  "os.ReadFile",
			good: "os.Args",
		},
		{
			name: "registerRootOperation value use",
			rule: "root-operations-are-reads",
			files: map[string]string{
				"lycaon/internal/api/api.go": "package api\n\ntype generatedOperation struct{ Method string }\nvar getOp = generatedOperation{Method: \"GET\"}\nfunc registerRootOperation(any, generatedOperation) {}\nvar fn = registerRootOperation\n",
			},
			file: "internal/api/api.go",
			line: 6,
			fn:   "<package>",
			bad:  "var fn = registerRootOperation",
			good: "func f() { registerRootOperation(nil, getOp) }",
		},
		{
			name: "Waits.EnterSleep value use",
			rule: "enter-sleep-names-its-mover-and-hold",
			files: map[string]string{
				"lycaon/internal/coordinator/loopwake/waits.go": "package loopwake\n\ntype SleepMover string\ntype SleepHoldKind string\nconst SleepMoverHost SleepMover = \"host\"\nconst SleepHoldNone SleepHoldKind = \"none\"\ntype Waits struct{}\nfunc (Waits) EnterSleep(int, int, int, int, int, int, SleepMover, SleepHoldKind) {}\nfunc ok(w Waits) { w.EnterSleep(0, 0, 0, 0, 0, 0, SleepMoverHost, SleepHoldNone) }\nfunc bad(w Waits) { _ = w.EnterSleep }\n",
			},
			file: "internal/coordinator/loopwake/waits.go",
			line: 10,
			fn:   "bad",
			bad:  "_ = w.EnterSleep",
			good: "_ = w",
		},
		{
			name: "a test decides alone whether Python is required",
			rule: "bundled-python-requirement-has-one-reader",
			files: map[string]string{
				"lycaon/internal/testutil/bundledpython/bundledpython.go": "package bundledpython\n\nimport \"os\"\n\nfunc Required() bool { return os.Getenv(\"PW_REQUIRE_NATIVE_QUAL\") == \"1\" }\n",
				"lycaon/internal/app/app_test.go":                         "package app\n\nimport \"os\"\n\nvar required = os.Getenv(\"PW_REQUIRE_NATIVE_QUAL\")\n",
			},
			file: "internal/app/app_test.go",
			line: 5,
			fn:   "<package>",
			bad:  "PW_REQUIRE_NATIVE_QUAL",
			good: "HOME",
		},
		{
			name: "context.WithValue value use",
			rule: "no-context-carried-catalog-or-view",
			files: map[string]string{
				"lycaon/internal/extpacks/extpacks.go": "package extpacks\n\ntype EffectiveCatalog struct{}\n",
				"lycaon/internal/catalogview/view.go":  "package catalogview\n\ntype View struct{}\n",
				"lycaon/internal/fixture/ctx.go":       "package fixture\n\nimport \"context\"\n\nvar fn = context.WithValue\n",
			},
			file: "internal/fixture/ctx.go",
			line: 5,
			fn:   "<package>",
			bad:  "context.WithValue",
			good: "context.Background",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := "lycaon/" + tc.file
			row := argumentCase{
				tc.rule, tc.file, strings.Replace(tc.files[path], tc.bad, "$", 1),
				tc.bad, tc.good, tc.line, tc.files,
			}
			id := invariants.ID{Call: "calls_to", Finding: "value_use", Key: tc.file + ":" + tc.fn}
			switch tc.name {
			case "pongo2.FromString value use",
				"production os.Getenv PW_REQUIRE_NATIVE_QUAL",
				"a test decides alone whether Python is required",
				"exec.HostLaunch non-constant subject outside forwarder":
				id = invariants.ID{Call: "check", Finding: "violation", Key: tc.file + ":" + tc.fn}
			}
			row.checkID(t, forbiddencalls.Family, id)
		})
	}
}

func TestWorkerReadsNoRegisteredProjectRootsInvariant(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-reads-no-registered-project-roots")
	base := map[string]string{
		"lycaon/internal/project/roots.go": "package project\n" +
			"type Project struct{}\n" +
			"func (*Project) SourceRoots() []any { return nil }\n" +
			"func RootRefsFrom(any) []any { return nil }\n" +
			"func ObservationRoots(any) []any { return nil }\n" +
			"func SubstituteWorktreeRoots(any, any) []any { return nil }\n",
		"lycaon/internal/worker/workspace_roots.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc TaskRootRefs() { _ = project.RootRefsFrom(nil) }\n",
		"lycaon/internal/worker/workspace_claim.go": "package worker\nfunc claim() { TaskRootRefs() }\n",
		"lycaon/internal/worker/chat_folders.go":    "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\ntype ChatFolders struct{}\nfunc (ChatFolders) describe() { _ = project.RootRefsFrom(nil) }\nfunc (ChatFolders) current() { _ = project.RootRefsFrom(nil) }\n",
	}
	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)
	})
	for name, tc := range map[string]struct {
		files  map[string]string
		file   string
		line   int
		column int
		site   string
	}{
		"direct RootRefsFrom in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_claim.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc claim() { _ = project.RootRefsFrom(nil) }\n",
			}),
			file:   "internal/worker/workspace_claim.go",
			line:   3,
			column: 20,
			site:   "claim:RootRefsFrom",
		},
		"second worktree substitution in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_roots.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc TaskRootRefs() {\n\t_ = project.RootRefsFrom(nil)\n\t_ = project.SubstituteWorktreeRoots(nil, nil)\n}\n",
			}),
			file:   "internal/worker/workspace_roots.go",
			line:   5,
			column: 6,
			site:   "TaskRootRefs:SubstituteWorktreeRoots",
		},
		"ObservationRoots in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_claim.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc claim() { _ = project.ObservationRoots(nil) }\n",
			}),
			file:   "internal/worker/workspace_claim.go",
			line:   3,
			column: 20,
			site:   "claim:ObservationRoots",
		},
		"SourceRoots in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_claim.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc claim(p *project.Project) { _ = p.SourceRoots() }\n",
			}),
			file:   "internal/worker/workspace_claim.go",
			line:   3,
			column: 38,
			site:   "claim:SourceRoots",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, "lycaon/"+tc.file, tc.line, tc.column, invariants.ID{Call: "check", Finding: "violation", Key: tc.file + ":" + tc.site})
		})
	}
}

func TestLaneBaseFromWorkerDependenciesInvariant(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "lane-base-from-worker-dependencies")
	base := map[string]string{
		"lycaon/internal/workerlane/facts.go":               "package workerlane\ntype Service struct{}\nfunc (*Service) FactsFor() {}\n",
		"lycaon/internal/worker/worker_lanes.go":            "package worker\nfunc assign() {}\n",
		"lycaon/internal/worker/promote_output.go":          "package worker\nfunc childOverlaysOf() {}\n",
		"lycaon/internal/worker/task_worker.go":             "package worker\ntype scope struct{ BaseOverlayID string }\nfunc resolveTaskBaseResultID(s scope) string { return s.BaseOverlayID }\nfunc checkTaskBaseFolders(s scope) string { return s.BaseOverlayID }\nfunc roundFocus(s scope) string { return s.BaseOverlayID }\n",
		"lycaon/internal/worker/settlement_continuation.go": "package worker\nfunc buildContinuationTask(s scope) string { return s.BaseOverlayID }\n",
		"lycaon/internal/worker/stacked_parent.go":          "package worker\ntype BranchService struct{}\nfunc (*BranchService) stackedParentCheckpoint(s scope) string { return s.BaseOverlayID }\n",
		"lycaon/internal/worker/session_page.go":            "package worker\ntype scope struct{ BaseOverlayID string }\nfunc validatePrerequisites(s scope) string { return s.BaseOverlayID }\n",
	}
	t.Run("clean with exempt start reader", func(t *testing.T) {
		t.Parallel()
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)
	})
	t.Run("reads BaseOverlayID in promote_output", func(t *testing.T) {
		t.Parallel()
		files := invariantstest.With(base, map[string]string{
			"lycaon/internal/worker/promote_output.go": "package worker\ntype scope struct{ BaseOverlayID string }\nfunc childOverlaysOf(s scope) string { return s.BaseOverlayID }\n",
		})
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/worker/promote_output.go", 3, 47, invariants.ID{Call: "check", Finding: "violation", Key: "internal/worker/promote_output.go:childOverlaysOf"})
	})
}

// workerstate.ResultFacts may be populated only inside workerops.Reader.resultFactsForRound.
func TestWorkerResultFactsBuiltInOnePlace(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/workerstate/result.go": `package workerstate

type ResultFacts struct {
	Settled bool
}
`,
		"lycaon/internal/workerops/facts.go": `package workerops

import "github.com/lycaon/lycaon/internal/workerstate"

type Reader struct{}

func (r Reader) resultFactsForRound() workerstate.ResultFacts {
	return workerstate.ResultFacts{Settled: true}
}

func (r Reader) zeroReturn() workerstate.ResultFacts {
	return workerstate.ResultFacts{}
}

func (r Reader) duplicateBuilder() workerstate.ResultFacts {
	return workerstate.ResultFacts{Settled: true}
}
`,
	}
	res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "worker-result-facts-built-in-one-place"))
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/workerops/facts.go", 16, res.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workerops/facts.go:duplicateBuilder"})
}

func TestWorkerResultRoundsGroupedInOnePlace(t *testing.T) {
	files := map[string]string{
		"lycaon/internal/overlayplan/plan.go": `package overlayplan

type LatestResult struct {
	Worker string
}
`,
		"lycaon/internal/workerroster/roster.go": `package workerroster

import "github.com/lycaon/lycaon/internal/overlayplan"

type Source struct{}

func (s Source) LatestResults() overlayplan.LatestResult {
	return overlayplan.LatestResult{Worker: "a"}
}

func (s Source) zeroReturn() overlayplan.LatestResult {
	return overlayplan.LatestResult{}
}

func (s Source) duplicateBuilder() overlayplan.LatestResult {
	return overlayplan.LatestResult{Worker: "b"}
}
`,
	}
	res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "worker-result-rounds-grouped-in-one-place"))
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/workerroster/roster.go", 16, 9, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workerroster/roster.go:duplicateBuilder"})
}
