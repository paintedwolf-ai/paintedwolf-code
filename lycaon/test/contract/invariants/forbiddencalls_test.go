package invariants_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var goleakTree = map[string]string{
	"lycaon/internal/testutil/resourceguard/leakcheck.go": "package resourceguard\n\nfunc VerifyNoLeaks() {}\n",
	"lycaon/internal/app/app_test.go":                     "package app\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
}

// The family invariantstest.Fails on each kind of drift, shown on real rows.
func TestForbiddenCallsFailClosed(t *testing.T) {
	t.Parallel()
	goleak := invariantstest.Rule(t, forbiddencalls.Family, "goleak-through-testutil")
	adapters := invariantstest.Rule(t, forbiddencalls.Family, "agent-adapters-reach-files-through-the-door")
	adapterTree := map[string]string{
		"lycaon/internal/fseffect/door.go":            "package fseffect\n",
		"lycaon/internal/tools/projectpaths/paths.go": "package projectpaths\n",
		"lycaon/internal/tools/native/tool.go":        "package native\n",
		"lycaon/internal/httpaction/action.go":        "package httpaction\n",
		"lycaon/internal/commandprogram/program.go":   "package commandprogram\n",
	}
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
			"lycaon/go.mod":                       "module github.com/lycaon/lycaon\n\ngo 1.26\n\nrequire go.uber.org/goleak v0.0.0\n\nreplace go.uber.org/goleak => ./third_party/goleak\n",
			"lycaon/third_party/goleak/go.mod":    "module go.uber.org/goleak\n\ngo 1.26\n",
			"lycaon/third_party/goleak/goleak.go": "package goleak\n\nfunc VerifyNone(any) {}\n",
			"lycaon/internal/testutil/helper.go":  "package testutil\n\nimport leak \"go.uber.org/goleak\"\n\nfunc helper() { leak.VerifyNone(nil) }\n",
		}), want: invariantstest.Violates},
		"renamed anchor": {rule: goleak, files: invariantstest.With(goleakTree, map[string]string{
			"lycaon/internal/testutil/resourceguard/leakcheck.go": "package resourceguard\n\nfunc VerifyLeaks() {}\n",
		}), want: invariantstest.MissesAnchor},
		"stale exemption": {rule: adapters, files: adapterTree, want: invariantstest.StaleExemption},
		"empty corpus":    {rule: goleak, files: nil, want: invariantstest.Fails},
		"unparsable file": {rule: goleak, files: invariantstest.With(goleakTree, map[string]string{
			"lycaon/internal/app/broken.go": "package app\n\nfunc (\n",
		}), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 0)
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
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "process-launches-use-the-typed-door")), invariantstest.Violates, 4)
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
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "process-launches-use-the-typed-door")), invariantstest.Violates, 2)
}

// An engine call made while depsMu is held invariantstest.Fails; the snapshot-then-unlock
// shape invariantstest.Passes.
func TestRuntimeLockFiresOnlyWhileHeld(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/coordinator/runtime.go": "package coordinator\n\nimport \"sync\"\n\ntype stub struct{}\n\nfunc (*stub) Call() {}\n\n" +
			"type Runtime struct {\n\tdepsMu    sync.Mutex\n\tassembler *stub\n\tkicks     *stub\n\tboard     *stub\n\tloop      *stub\n}\n\n" +
			"func (r *Runtime) Bad() {\n\tr.depsMu.Lock()\n\tdefer r.depsMu.Unlock()\n\tr.assembler.Call()\n}\n\n" +
			"func (r *Runtime) Good() {\n\tr.depsMu.Lock()\n\ta := r.assembler\n\tr.depsMu.Unlock()\n\ta.Call()\n}\n",
	}
	res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "runtime-methods-release-deps-mu-before-engine-calls"))
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	if !strings.Contains(res.Violations[0].Message, "Bad") {
		t.Fatalf("flagged the wrong method: %v", res.Violations)
	}
}

// A direct read of the guarded field invariantstest.Fails; reads through the accessor pass.
func TestLoopAdmissionDepsReadThroughAccessor(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/coordinator/loopwake/admission.go": "package loopwake\n\nimport \"sync\"\n\n" +
			"type Admission struct {\n\tdepsMu sync.RWMutex\n\tdeps   int\n}\n\n" +
			"func (l *Admission) setDeps(d int) { l.depsMu.Lock(); l.deps = d; l.depsMu.Unlock() }\n" +
			"func (l *Admission) loopDeps() int { l.depsMu.RLock(); defer l.depsMu.RUnlock(); return l.deps }\n" +
			"func (l *Admission) Good() int     { return l.loopDeps() }\n" +
			"func (l *Admission) Bad() int      { return l.deps }\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "loop-admission-deps-read-through-accessor")), invariantstest.Violates, 1)
}

// credentialStreamFixture declares the credential-stream primitives the rule
// anchors on and one covered credential reader, so fixture trees carry the
// non-empty credential population the rule requires.
var credentialStreamFixture = map[string]string{
	"lycaon/internal/repochange/credential_epoch.go": "package repochange\n\n" +
		"type CredentialWatchCoverage struct{ Complete bool }\n\n" +
		"func CredentialCoverage(root string) CredentialWatchCoverage { return CredentialWatchCoverage{} }\n" +
		"func CredentialEpochCurrentByKey(key string, epoch any) bool { return false }\n" +
		"func CurrentCredentialEpochByKey(key string) any { return nil }\n",
	"lycaon/internal/credreader/credreader.go": "package credreader\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
		"func fresh(cov repochange.CredentialWatchCoverage, key string, epoch any) bool {\n\treturn cov.Complete && repochange.CredentialEpochCurrentByKey(key, epoch)\n}\n",
}

// Comparing an epoch with nil asks whether one exists; comparing two
// repochange epochs (directly, stored in structs, or via .Value) trusts
// freshness and needs watch coverage, while unrelated int64 counters do not.
func TestEpochComparisonDistinguishesPresenceFromFreshness(t *testing.T) {
	t.Parallel()
	for expression, freshness := range map[string]bool{
		"epochPtr != nil":                      false,
		"nil == state.epochPtr":                false,
		"(epochPtr) != (nil)":                  false,
		"replicaEpoch != otherReplicaEpoch":    false,
		"snap.state == wantState":              false,
		"epoch == observed":                    true,
		"state.epoch != captured.epoch":        true,
		"epoch.Value == observed.Value":        true,
		"ev.WorktreeEpoch == rawEpoch":         true,
		"localA == localB":                     true,
		"repochange.EpochCurrent(root, epoch)": true,
	} {
		t.Run(expression, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/repochange/notify.go": "package repochange\n\ntype Epoch struct{ Value uint64 }\ntype Event struct{ WorktreeEpoch uint64 }\nfunc EpochCurrent(root string, epoch Epoch) bool { return false }\n",
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"type epochState struct {\n\tepoch    repochange.Epoch\n\tepochPtr *repochange.Epoch\n}\n\n" +
					"type snapshot struct {\n\tstate  int\n\tepochs map[string]repochange.Epoch\n}\n\n" +
					"func probe(root string, epoch, observed repochange.Epoch, epochPtr *repochange.Epoch, state, captured epochState, ev repochange.Event, rawEpoch uint64, replicaEpoch, otherReplicaEpoch int64, wantState int) {\n" +
					"\tlocalA, localB := epoch.Value, observed.Value\n" +
					"\tsnap := snapshot{state: wantState, epochs: make(map[string]repochange.Epoch)}\n" +
					"\t_, _, _, _, _, _, _, _, _, _, _ = repochange.EpochCurrent, epoch, observed, epochPtr, state, captured, ev, rawEpoch, replicaEpoch, otherReplicaEpoch, localA\n" +
					"\t_, _, _ = localB, snap, wantState\n" +
					"\tif " + expression + " {\n\t}\n}\n",
			}
			files = invariantstest.With(files, credentialStreamFixture)
			want := invariantstest.Passes
			if freshness {
				want = invariantstest.Violates
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, "epoch-fast-paths-consult-watch-coverage"))), want, 1)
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
		"lycaon/internal/repochange/notify.go": "package repochange\n\nfunc EpochCurrent(root string, epoch any) bool { return false }\nfunc Coverage(root string) bool { return false }\n",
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
		count int
	}{
		"credential epoch guarded only by worktree coverage": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"func fresh(k string, e any) bool { return repochange.Coverage(k) && repochange.CredentialEpochCurrentByKey(k, e) }\n",
			},
			want: invariantstest.Violates,
		},
		"worktree epoch guarded only by credential coverage": {
			extra: map[string]string{
				"lycaon/internal/probe/probe.go": "package probe\n\nimport \"github.com/lycaon/lycaon/internal/repochange\"\n\n" +
					"func fresh(k string, e any) bool { return repochange.CredentialCoverage(k).Complete && repochange.EpochCurrent(k, e) }\n",
			},
			want: invariantstest.Violates,
		},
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

import "github.com/lycaon/lycaon/internal/guard"

func check(root string) bool {
	guard := struct{ Check func(string) bool }{guard.Check}
	return guard.Check(root)
}
`,
			},
			want:  invariantstest.Unresolved,
			count: 2,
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
			wantCount := tc.count
			if wantCount == 0 {
				wantCount = 1
			}
			files := invariantstest.With(invariantstest.With(base, credentialStreamFixture), tc.extra)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, wantCount)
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
			path: "lycaon/internal/pongoplain/sets.go",
			src:  pongoImport + "func f(l any) { set := pongo2.NewSet(\"x\", l); _ = set }\n", want: invariantstest.Passes,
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
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, forbiddencalls.Family, "pongo-templates-carry-the-host-ceiling")), tc.want, 1)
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

func TestApprovalPlaneNoSystemDenyTypedWrites(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "approval-plane-has-no-system-deny")
	base := map[string]string{
		"lycaon/internal/gate/verdict.go": `package gate
type Verdict string
const (
	Ask Verdict = "ask"
	Silent Verdict = "silent"
)
`,
		"lycaon/internal/hitl/approval.go": `package hitl
type ApprovalResult struct {
	Denied bool
	Note   string
}
`,
		"lycaon/internal/settings/rule_gate.go": `package settings
import "github.com/lycaon/lycaon/internal/hitl"
func deniedByRules() *hitl.ApprovalResult { return &hitl.ApprovalResult{Denied: true} }
func controlPlaneDenyResult() *hitl.ApprovalResult { return &hitl.ApprovalResult{Denied: true} }
`,
	}

	// Explicitly permitted constructors pass.
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)

	// Alias of gate.Verdict declaring an extra constant violates gate_verdicts independently of Denied writes;
	// a distinct defined type does not.
	verdictAlias := invariantstest.With(base, map[string]string{
		"lycaon/internal/gate/verdict.go": `package gate
type Verdict string
type verdictAlias = Verdict
const (
	Ask    Verdict      = "ask"
	Silent Verdict      = "silent"
	Hidden verdictAlias = "deny"
)
`,
	})
	aliasRes := invariants.Evaluate(invariantstest.Fixture(t, verdictAlias), rule)
	invariantstest.Expect(t, aliasRes, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, aliasRes.Violations, "lycaon/internal/gate/verdict.go", 7, 2, invariants.ID{Call: "gate_verdicts", Finding: "only_in_registered", Key: "Hidden"})

	distinctDefined := invariantstest.With(base, map[string]string{
		"lycaon/internal/gate/verdict.go": `package gate
type Verdict string
type OtherVerdict string
const (
	Ask    Verdict      = "ask"
	Silent Verdict      = "silent"
	Other  OtherVerdict = "other"
)
`,
	})
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, distinctDefined), rule), invariantstest.Passes, 0)

	// Two writes in the same permitted function fail at that exact site.
	twoInPermitted := invariantstest.With(base, map[string]string{
		"lycaon/internal/settings/rule_gate.go": `package settings
import "github.com/lycaon/lycaon/internal/hitl"
func deniedByRules(flag bool) *hitl.ApprovalResult {
	if flag {
		return &hitl.ApprovalResult{Denied: true}
	}
	return &hitl.ApprovalResult{Denied: true}
}
func controlPlaneDenyResult() *hitl.ApprovalResult { return &hitl.ApprovalResult{Denied: true} }
`,
	})
	twoRes := invariants.Evaluate(invariantstest.Fixture(t, twoInPermitted), rule)
	invariantstest.Expect(t, twoRes, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, twoRes.Violations, "lycaon/internal/settings/rule_gate.go", 7, 30, invariants.ID{Call: "check", Finding: "multiple_denies", Key: "internal/settings/rule_gate.go:deniedByRules"})

	// Nearby legal cases: const-false writes, non-deny literals, reads, and harmless same-named structs pass.
	legal := invariantstest.With(base, map[string]string{
		"lycaon/internal/other/legal.go": `package other
import "github.com/lycaon/lycaon/internal/hitl"
const neverDeny = false
type ApprovalResult struct{ Denied bool }
func okCases() bool {
	a := hitl.ApprovalResult{Note: "ok"}
	b := hitl.ApprovalResult{Denied: false}
	c := hitl.ApprovalResult{Denied: neverDeny}
	a.Denied = false
	b.Denied = neverDeny
	local := ApprovalResult{Denied: true}
	return a.Denied || b.Denied || c.Denied || local.Denied
}
`,
	})
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, legal), rule), invariantstest.Passes, 0)

	// Typed writes that must violate at exact file, line, column, and finding ID.
	violations := []struct {
		name string
		src  string
		line int
		col  int
	}{
		{
			name: "field_assign_true",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f() { var r hitl.ApprovalResult; r.Denied = true; _ = r }\n",
			line: 3, col: 39,
		},
		{
			name: "field_assign_nonliteral",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f(flag bool) { var r hitl.ApprovalResult; r.Denied = flag; _ = r }\n",
			line: 3, col: 48,
		},
		{
			name: "nonliteral_initializer",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f(flag bool) { _ = hitl.ApprovalResult{Denied: flag} }\n",
			line: 3, col: 45,
		},
		{
			name: "unkeyed_literal",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f() { _ = hitl.ApprovalResult{true, \"\"} }\n",
			line: 3, col: 36,
		},
		{
			name: "aliased_type_literal",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\ntype localResult = hitl.ApprovalResult\nfunc f() { _ = localResult{Denied: true} }\n",
			line: 4, col: 28,
		},
		{
			name: "elided_composite_literal",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f() { _ = []*hitl.ApprovalResult{{Denied: true}} }\n",
			line: 3, col: 40,
		},
		{
			name: "embedded_selector_write",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\ntype wrap struct{ hitl.ApprovalResult }\nfunc f() { var w wrap; w.Denied = true; _ = w }\n",
			line: 4, col: 24,
		},
		{
			name: "compound_multi_result_assign",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc pair() (bool, error) { return false, nil }\nfunc f() { var r hitl.ApprovalResult; r.Denied, _ = pair(); _ = r }\n",
			line: 4, col: 39,
		},
		{
			name: "range_assign_lhs",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f(xs []bool) { var r hitl.ApprovalResult; for _, r.Denied = range xs {}; _ = r }\n",
			line: 3, col: 55,
		},
		{
			name: "address_taken_field",
			src:  "package other\nimport \"github.com/lycaon/lycaon/internal/hitl\"\nfunc f() { var r hitl.ApprovalResult; _ = &r.Denied }\n",
			line: 3, col: 43,
		},
	}
	for _, tc := range violations {
		t.Run(tc.name, func(t *testing.T) {
			files := invariantstest.With(base, map[string]string{
				"lycaon/internal/other/bad.go": tc.src,
			})
			res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/other/bad.go", tc.line, tc.col, invariants.ID{
				Call:    "check",
				Finding: "violation",
				Key:     fmt.Sprintf("internal/other/bad.go:%d", tc.line),
			})
		})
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
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, tc.wantCount)
		})
	}
}

func TestEnvelopeOnlyToolsRejectNativeToolkitPathEscapeReject(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "envelope-only-tools-use-safecmd")
	base := map[string]string{
		"lycaon/internal/tools/safecmd/safecmd.go":         "package safecmd\n",
		"lycaon/internal/tools/projectpaths/paths.go":      "package projectpaths\n\nfunc ResolveRead() {}\n",
		"lycaon/internal/confine/confine.go":               "package confine\n\nfunc DefaultConfinement() {}\n",
		"lycaon/internal/tools/native/toolkit/toolkit.go":  "package toolkit\n\nfunc PathEscapeReject() {}\n",
		"lycaon/internal/tools/native/survey/find.go":      "package survey\n",
		"lycaon/internal/tools/native/survey/find_walk.go": "package survey\n",
		"lycaon/internal/tools/native/survey/grep.go":      "package survey\n",
		"lycaon/internal/tools/native/jq/decode.go":        "package jq\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)

	violating := invariantstest.With(base, map[string]string{
		"lycaon/internal/tools/native/survey/find.go": "package survey\n\nimport \"github.com/lycaon/lycaon/internal/tools/native/toolkit\"\n\nfunc find() { toolkit.PathEscapeReject() }\n",
	})
	res := invariants.Evaluate(invariantstest.Fixture(t, violating), rule)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/tools/native/survey/find.go", 5, 23, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/native/survey/find.go:5"})
}

func TestExtensionHandlersRejectEffectiveCatalogWithOmitted(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "extension-handlers-submit-one-intent")
	base := map[string]string{
		"lycaon/internal/extpacks/extpacks.go": "package extpacks\n\n" +
			"func PrepareInstall() {}\n" +
			"func PrepareInstallMeta() {}\n" +
			"func PrepareRemoval() {}\n" +
			"func PrepareUpdate() {}\n" +
			"func PrepareReload() {}\n" +
			"func PrepareLockDesired() {}\n" +
			"func ApplyMutationToState() {}\n" +
			"func PrepareMetaMemberMutation() {}\n" +
			"func EncodeDesired() {}\n" +
			"func EncodeLock() {}\n" +
			"func AcquireIntentLocks() {}\n" +
			"type EffectiveCatalog struct{}\n" +
			"func (*EffectiveCatalog) WithOmitted() *EffectiveCatalog { return nil }\n",
		"lycaon/internal/api/extensionadmin/extensions.go": "package extensionadmin\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), rule), invariantstest.Passes, 0)

	violating := invariantstest.With(base, map[string]string{
		"lycaon/internal/api/extensionadmin/extensions.go": "package extensionadmin\n\nimport \"github.com/lycaon/lycaon/internal/extpacks\"\n\nfunc handle(c *extpacks.EffectiveCatalog) { _ = c.WithOmitted() }\n",
	})
	res := invariants.Evaluate(invariantstest.Fixture(t, violating), rule)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/api/extensionadmin/extensions.go", 5, 51, invariants.ID{Call: "check", Finding: "violation", Key: "internal/api/extensionadmin/extensions.go:5"})
}

func TestRestrictedFunctionValueUsesAreReported(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		rule  string
		files map[string]string
		file  string
		line  int
	}{
		{
			name: "pongoplain.Compile value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/lycaon/lycaon/internal/pongoplain\"\n\nvar fn = pongoplain.Compile\n",
			}),
			file: "internal/p/p.go",
			line: 5,
		},
		{
			name: "pongo2.FromString value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/flosch/pongo2/v6\"\n\nvar fn = pongo2.FromString\n",
			}),
			file: "internal/p/p.go",
			line: 5,
		},
		{
			name: "pongo2 Template.Execute value use",
			rule: "pongo-templates-carry-the-host-ceiling",
			files: invariantstest.With(pongoStub, map[string]string{
				"lycaon/internal/p/p.go": "package p\n\nimport \"github.com/flosch/pongo2/v6\"\n\nfunc f(t *pongo2.Template) { _ = t.Execute }\n",
			}),
			file: "internal/p/p.go",
			line: 5,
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
		},
		{
			name: "trust-chain os function value use",
			rule: "trust-chain-has-closed-inputs",
			files: map[string]string{
				"lycaon/internal/confine/confine.go": "package confine\n\nimport \"os\"\n\nfunc CommandWithLaunchMark() { _ = os.ReadFile }\nfunc runHelper() {}\n",
			},
			file: "internal/confine/confine.go",
			line: 5,
		},
		{
			name: "registerRootOperation value use",
			rule: "root-operations-are-reads",
			files: map[string]string{
				"lycaon/internal/api/api.go": "package api\n\ntype generatedOperation struct{ Method string }\nvar getOp = generatedOperation{Method: \"GET\"}\nfunc registerRootOperation(any, generatedOperation) {}\nvar fn = registerRootOperation\n",
			},
			file: "internal/api/api.go",
			line: 6,
		},
		{
			name: "Waits.EnterSleep value use",
			rule: "enter-sleep-names-its-mover-and-hold",
			files: map[string]string{
				"lycaon/internal/coordinator/loopwake/waits.go": "package loopwake\n\ntype SleepMover string\ntype SleepHoldKind string\nconst SleepMoverHost SleepMover = \"host\"\nconst SleepHoldNone SleepHoldKind = \"none\"\ntype Waits struct{}\nfunc (Waits) EnterSleep(int, int, int, int, int, int, SleepMover, SleepHoldKind) {}\nfunc ok(w Waits) { w.EnterSleep(0, 0, 0, 0, 0, 0, SleepMoverHost, SleepHoldNone) }\nfunc bad(w Waits) { _ = w.EnterSleep }\n",
			},
			file: "internal/coordinator/loopwake/waits.go",
			line: 10,
		},
		{
			name: "a test decides alone whether Python is required",
			rule: "bundled-python-requirement-has-one-reader",
			files: map[string]string{
				"lycaon/internal/testutil/bundledpython/bundledpython.go": "package bundledpython\n\nimport \"os\"\n\nfunc Required() bool { return os.Getenv(\"PW_REQUIRE_NATIVE_QUAL\") == \"1\" }\n",
				"lycaon/internal/app/app_test.go":                         "package app\n\nimport \"os\"\n\nvar other = os.Getenv(\"HOME\")\nvar required = os.Getenv(\"PW_REQUIRE_NATIVE_QUAL\")\n",
			},
			file: "internal/app/app_test.go",
			line: 6,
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
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, tc.rule)
			rule.Exempt = nil
			res := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			f := res.Violations[0]
			invariantstest.ExpectSite(t, res.Violations, "lycaon/"+tc.file, tc.line, f.Column, f.ID())
		})
	}
}
