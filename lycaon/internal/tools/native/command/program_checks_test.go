package command_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

type checkFixture struct {
	*programtest.Fixture
	out *tools.ToolInvocationOut
}

func newCheckFixture(t *testing.T, declared string) *checkFixture {
	f := &checkFixture{Fixture: programtest.New(t, programtest.Options{}), out: &tools.ToolInvocationOut{}}
	f.Runtime.DeclaredCommand = func(string) string { return declared }
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = f.out }
	return f
}

func (f *checkFixture) check(t *testing.T, source string) command.ProgramOutcome {
	t.Helper()
	raw, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run check", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode check", json.Unmarshal([]byte(raw), &result))
	return result
}

// The run recorded for a program is what its checks judged; the program's own
// status and output stay its own.
func TestProgramChecksRecordWhatTheyJudged(t *testing.T) {
	const declared = "value=$(printf checked); printf '%s' \"$value\""
	cases := []struct {
		name, source, text, verdict, stdout string
		status, checked                     int
	}{
		{"declared", "verify", declared, api.SourceVerdictPassed, "checked", 0, 0},
		{"piped", "printf ok | verify", "printf ok", api.SourceVerdictPassed, "ok", 0, 0},
		{"failure survives a later success", "false | verify; printf later", "false", api.SourceVerdictFailed, "later", 0, 1},
		{"failure inside the check", "{ external -- /bin/sh -c 'exit 7'; printf reported; } | verify", "{ external -- /bin/sh -c 'exit 7'; printf reported; }", api.SourceVerdictFailed, "reported", 7, 7},
		{"failure outside the check", "false; printf ok | verify", "printf ok", api.SourceVerdictPassed, "ok", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCheckFixture(t, declared)
			result := f.check(t, c.source)
			if result.Status != c.status || result.Stdout != c.stdout || result.Outcome != c.verdict {
				t.Errorf("result = %+v", result)
			}
			if v := result.Verification; v == nil || v.Scope != "check" || v.ProgramID != result.ProgramID || v.Verdict != c.verdict {
				t.Errorf("verification = %+v", v)
			}
			if run := f.out.SourceRun; run == nil || !run.IsCheck || run.Command != c.text || run.Verdict != c.verdict || run.ExitCode != c.checked || run.ProgramID != result.ProgramID {
				t.Errorf("run = %+v", run)
			}
		})
	}
}

// A command without a verify is a check only when it is the project's own.
func TestOnlyTheDeclaredCommandIsACheckWithoutVerify(t *testing.T) {
	for source, isCheck := range map[string]bool{"printf ok": true, "printf other": false} {
		f := newCheckFixture(t, "printf ok")
		_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": source},
			(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
		testutil.FailErr(t, "run "+source, err)
		if f.out.SourceRun == nil || f.out.SourceRun.IsCheck != isCheck {
			t.Errorf("%s stated %+v, want check %v", source, f.out.SourceRun, isCheck)
		}
	}
}

func TestCheckWithoutASubjectStartsNothing(t *testing.T) {
	for source, code := range map[string]policycode.Code{
		"printf before; verify":        policycode.VerifyCommandUndeclared,
		"printf before; verify p1":     policycode.ToolArgsInvalid,
		"printf before; verify p1 p2":  policycode.CommandOperandInvalid,
		"check() { a | verify; }; all": policycode.CommandSyntaxUnsupported,
	} {
		f := newCheckFixture(t, "")
		f.Runtime.ProgressStore = f.ProgressStore()
		_, err := f.Call(t, t.Context(), source)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != code || len(f.Programs(t)) != 0 {
			t.Errorf("%s: programs=%v error=%v", source, f.Programs(t), err)
		}
	}
}

func TestCheckWithoutASubjectWhereChecksMayNotRun(t *testing.T) {
	f := newCheckFixture(t, "")
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name != "verify" }))
	_, err := f.Call(t, ctx, "verify")
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.CommandEffectNotAllowed || len(f.Programs(t)) != 0 {
		t.Fatalf("programs=%v error=%v", f.Programs(t), err)
	}
}

func TestRefusedCheckIsUnverifiable(t *testing.T) {
	f := newCheckFixture(t, "")
	f.Runtime.ExternalHidden = true
	result := f.check(t, "external -- /bin/echo never | verify")
	if result.Outcome != api.SourceVerdictUnverifiable || f.out.SourceRun == nil || f.out.SourceRun.Verdict != api.SourceVerdictUnverifiable {
		t.Fatalf("result=%+v run=%+v", result, f.out.SourceRun)
	}
}

func TestCheckWithRunningJobsHasNoVerdictYet(t *testing.T) {
	f := newCheckFixture(t, "")
	if result := f.check(t, "sleep 5 & printf ok | verify"); result.Outcome != "" || f.out.SourceRun != nil {
		t.Fatalf("unsettled program stated %+v %+v", result, f.out.SourceRun)
	}
}

func TestParkedCheckRecordsItsSettledVerdict(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f := newParkFixture(t, program)
	runs := &recordedRuns{}
	f.Runtime.SourceRuns = runs
	raw, err := f.Call(t, t.Context(), "sleep 120 | verify")
	testutil.FailErr(t, "park check", err)
	recorded := <-f.parking.parked
	if f.out.SourceRun != nil {
		t.Fatalf("premature verdict %s %+v", raw, f.out.SourceRun)
	}
	program.EndWait()
	result := f.settledProgram(t, recorded)
	got := runs.recorded()
	if result.Outcome != api.SourceVerdictPassed || len(got) != 1 || !got[0].IsCheck || got[0].Command != "sleep 120" || got[0].Verdict != api.SourceVerdictPassed {
		t.Fatalf("settled=%+v runs=%+v", result, got)
	}
}

func TestCheckEvidenceCoversPublishedLaunchDrafts(t *testing.T) {
	const source = "{ external -- /bin/cat input.txt; external -- /bin/cat input.txt; } | verify"
	for _, tc := range []struct {
		name, source, stdout, verdict, capture string
		secondPublication                      bool
		exitCode                               int
	}{
		{name: "one revision", source: source, stdout: "first\nfirst\n", verdict: api.SourceVerdictPassed},
		{name: "two revisions", source: source, stdout: "first\nsecond\n", verdict: api.SourceVerdictUnverifiable, secondPublication: true},
		{name: "terminal capture", source: "/bin/cat input.txt", verdict: api.SourceVerdictPassed, capture: "terminal_capture"},
		{name: "snapshot capture", source: "./read-check.sh", verdict: api.SourceVerdictFailed, capture: "snapshot_capture", exitCode: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckFixture(t, tc.source)
			ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
			drafts := &testfixture.DiskDrafts{Publish: func(path, text string) error {
				if err := os.WriteFile(filepath.Join(f.Dir, path), []byte(text), 0o644); err != nil {
					return err
				}
				repochange.Notify(t.Context(), repochange.Event{
					ProjectDir: f.Dir, Kind: repochange.WorktreeChanged, Paths: []string{path}, Source: repochange.SourceMutation,
				})
				return nil
			}}
			testutil.FailErr(t, "write initial input", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("saved\n"), 0o644))
			if tc.exitCode != 0 {
				script := "#!/bin/sh\nread -r line < input.txt\n[ \"$line\" = first ] && exit 42\nexit 43\n"
				testutil.FailErr(t, "write source-check process", os.WriteFile(filepath.Join(f.Dir, "read-check.sh"), []byte(script), 0o755))
			}
			drafts.Type("input.txt", "first\n")
			if tc.secondPublication {
				drafts.OnSave = func() {
					if len(drafts.Calls()) == 1 {
						drafts.Type("input.txt", "second\n")
					}
				}
			}
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.EditorDocuments = drafts
				tc.Source.Observations = ledger.Inventory
				tc.Effects.Out = f.out
			}
			before, _ := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			if before == "" {
				t.Fatal("initial source identity unavailable")
			}
			if tc.capture == "" {
				if result := f.check(t, tc.source); result.Status != 0 || result.Stdout != tc.stdout || result.Outcome != tc.verdict {
					t.Fatalf("check = %+v", result)
				}
			} else {
				handler := (&command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Background: f.Background, DeclaredCommand: f.Runtime.DeclaredCommand}).Run
				_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": tc.source, tc.capture: map[string]any{}}, handler)
				testutil.FailErr(t, "capture check", err)
			}
			after, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			if after == "" || after == before || root == "" {
				t.Fatalf("draft did not change the source identity: before=%q after=%q root=%q", before, after, root)
			}
			if tc.secondPublication {
				after, root = "", ""
			}
			if run := f.out.SourceRun; run == nil || !run.IsCheck || run.Verdict != tc.verdict || run.ExitCode != tc.exitCode || run.SourceRevision != after || run.SourceRootDigest != root {
				t.Fatalf("evidence=%+v, want %s for %q at %q", run, tc.verdict, after, root)
			}
		})
	}
}
