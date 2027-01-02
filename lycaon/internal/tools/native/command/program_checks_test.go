package command_test

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/literal"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
		"printf before; verify":       policycode.VerifyCommandUndeclared,
		"printf before; verify p1":    policycode.ToolArgsInvalid,
		"printf before; verify p1 p2": policycode.CommandOperandInvalid,
		"verify; a | verify | verify": policycode.CommandSyntaxUnsupported,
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

// A rule a person saved for the verify tool still decides what a check runs,
// and nothing else the program does.
func TestSavedRulesForVerifyDecideChecks(t *testing.T) {
	for source, denied := range map[string]bool{
		"printf ok":               false,
		"printf ok | cat":         false,
		"printf ok | verify":      true,
		"printf ok | verify | wc": true,
		"verify":                  true,
	} {
		f, _ := newPipelineApprovalFixtureWith(t, []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryTool, Pattern: "verify", Effect: settings.ApprovalEffectDeny,
		}}, nil)
		f.Runtime.DeclaredCommand = func(string) string { return "printf declared" }
		raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": source}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
		})
		var result command.ProgramOutcome
		code := ""
		if reject := toolrejection.AsToolReject(err); reject != nil {
			code = reject.Code.String()
		} else {
			testutil.FailErr(t, "run "+source, err)
			testutil.FailErr(t, "decode "+source, json.Unmarshal([]byte(raw), &result))
			if result.Refusal != nil {
				code = result.Refusal.Code
			}
		}
		if (code == policycode.ApprovalRuleDenied.String()) != denied || !denied && code != "" {
			t.Errorf("%s ended with %q, want denied %v", source, code, denied)
		}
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
	f.Runtime.DeclaredCommand = func(string) string { return "sleep 120" }
	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": "sleep 120"},
		(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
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

// inputDraft is an open document of input.txt that holds texts one after the
// other, each until a launch saves it.
type inputDraft struct {
	tools.EditorDocuments
	dir   string
	texts []string
	// held keeps the document from being saved.
	held bool
}

func (d *inputDraft) SaveForAgentLaunch(ctx context.Context, _ string, _ sourcebranch.ID, _ tools.EditorAgentCall, _ func(string, int64) bool) (tools.EditorLaunchSave, error) {
	if len(d.texts) == 0 {
		return tools.EditorLaunchSave{}, nil
	}
	if d.held {
		return tools.EditorLaunchSave{Unsaved: []tools.EditorUnsavedDocument{{RootID: "r1", Path: "input.txt"}}}, nil
	}
	err := os.WriteFile(filepath.Join(d.dir, "input.txt"), []byte(d.texts[0]), 0o644)
	d.texts = d.texts[1:]
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: d.dir, Kind: repochange.WorktreeChanged, Paths: []string{"input.txt"}, Source: repochange.SourceMutation,
	})
	return tools.EditorLaunchSave{}, err
}

func (d *inputDraft) OpenDocument(context.Context, string, sourcebranch.ID, string, string) (tools.EditorDocumentText, bool, error) {
	return tools.EditorDocumentText{}, false, nil
}

func (d *inputDraft) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, _, _ string, _ bool, visit func(tools.EditorDocumentState) error) error {
	if len(d.texts) == 0 {
		return nil
	}
	return visit(tools.EditorDocumentState{ID: "input", RootID: "r1", Path: "input.txt", Revision: 1})
}

func (d *inputDraft) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

func TestCheckEvidenceCoversPublishedLaunchDrafts(t *testing.T) {
	const source = "{ external -- /bin/cat input.txt; external -- /bin/cat input.txt; } | verify"
	for _, tc := range []struct {
		name, source, stdout, verdict, capture string
		secondPublication                      bool
	}{
		{name: "one revision", source: source, stdout: "first\nfirst\n", verdict: api.SourceVerdictPassed},
		{name: "two revisions", source: source, stdout: "first\nsecond\n", verdict: api.SourceVerdictUnverifiable, secondPublication: true},
		{name: "terminal capture", source: "/bin/cat input.txt", verdict: api.SourceVerdictPassed, capture: "terminal_capture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckFixture(t, tc.source)
			ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
			drafts := &inputDraft{dir: f.Dir, texts: []string{"first\n"}}
			testutil.FailErr(t, "write initial input", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("saved\n"), 0o644))
			if tc.secondPublication {
				// The check saves once itself, and each launch once more.
				drafts.texts = []string{"first\n", "first\n", "second\n"}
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
			if run := f.out.SourceRun; run == nil || !run.IsCheck || run.Verdict != tc.verdict || run.ExitCode != 0 || run.SourceRevision != after || run.SourceRootDigest != root {
				t.Fatalf("evidence=%+v, want %s for %q at %q", run, tc.verdict, after, root)
			}
		})
	}
}

// A check saves open drafts before its first command runs, and only where the
// caller may change files. It proves nothing about the saved files when it may
// have read text that is not in them.
func TestCheckSavesDraftsOnlyWhenItRunsAndMayChangeFiles(t *testing.T) {
	for _, tc := range []struct {
		name, disk, verdict                 string
		ask, readOnly, held, refused, typed bool
	}{
		{name: "ordinary", disk: "draft\n", verdict: api.SourceVerdictPassed},
		{name: "draft that cannot be saved", held: true, disk: "saved\n", verdict: api.SourceVerdictPassed},
		{name: "typed during the check", typed: true, disk: "draft\n", verdict: api.SourceVerdictPassed},
		{name: "refused", refused: true, disk: "saved\n", verdict: api.SourceVerdictUnverifiable},
		{name: "Ask mode", ask: true, readOnly: true, disk: "saved\n", verdict: api.SourceVerdictPassed},
		{name: "read-only caller", readOnly: true, disk: "saved\n", verdict: api.SourceVerdictPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drafts := &inputDraft{held: tc.held}
			f := &checkFixture{out: &tools.ToolInvocationOut{}, Fixture: programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
				op := firstLineOperation()
				prepare := op.Prepare
				op.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
					if tc.refused {
						return command.NativePrepared{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"reason": "refused"})
					}
					prepared, err := prepare(ctx, paths, dispatch, request)
					prepared.Invoke = func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
						if tc.typed {
							drafts.texts = []string{"typed\n"}
						}
						return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
					}
					return prepared, err
				}
				return map[string]command.NativeOperation{"head": op}
			}})}
			ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
			drafts.dir, drafts.texts = f.Dir, []string{"draft\n"}
			input := filepath.Join(f.Dir, "input.txt")
			testutil.FailErr(t, "write input", os.WriteFile(input, []byte("saved\n"), 0o644))
			f.Configure = func(call *tools.ToolContext) {
				call.Effects.Out = f.out
				call.Source.EditorDocuments, call.Source.Observations = drafts, ledger.Inventory
				call.Source.AskMode, call.Source.ReadOnly = tc.ask, tc.readOnly
			}
			result := f.check(t, "head | verify")
			disk, err := os.ReadFile(input)
			testutil.FailErr(t, "read input", err)
			if string(disk) != tc.disk || result.Outcome != tc.verdict {
				t.Errorf("file %q, result %+v", disk, result)
			}
			version := ""
			if tc.name == "ordinary" {
				version, _ = sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			}
			if run := f.out.SourceRun; run == nil || run.SourceRevision != version {
				t.Errorf("run %+v, want version %q", run, version)
			}
			if result.Verification == nil || result.Verification.SourceChanged {
				t.Errorf("verification %+v", result.Verification)
			}
		})
	}
}

// declareObjective adds a progress row that declares checker against the
// fixture's present files, and gives the call a turn that owns it.
func (f *checkFixture) declareObjective(t *testing.T, ledger *sourceledger.Store, checker string) string {
	t.Helper()
	testutil.FailErr(t, "store the turn", store.NewSQL(f.Database).Transcript.AppendMessages(t.Context(), f.Session,
		api.Message{ID: "intent", Role: api.MessageRoleUser, Content: "Check it"},
		api.Message{ID: "assistant", Role: api.MessageRoleAssistant, Content: "Checking"}))
	revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	mutation := progresstest.Edit{Add: []progresstest.Item{{Label: "Pass the check", Objective: &progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: "source_tree", Identity: root, Version: revision},
		Predicate: progress.VerificationPredicate{Kind: "exit_status", Checker: checker, Selector: "all", Expected: "0"},
	}}}}
	added, err := f.ProgressStore().Apply(t.Context(), f.Session, mutation, progresstest.Turn{ID: "intent"})
	testutil.FailErr(t, "declare objective", err)
	f.Runtime.ProgressStore = f.ProgressStore()
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Identity.RootSessionID, tc.Turn.UserIntentID = f.Session, "intent"
		_, err := f.Database.ExecContext(t.Context(), "UPDATE invocation_receipts SET assistant_message_id='assistant' WHERE id=?", tc.Invocation.ID)
		testutil.FailErr(t, "attach the call to its message", err)
	}
	return added.AddedItemIDs[0]
}

// A progress row is decided by its declared check, run from the program's own
// start on one version of the files, however often the program runs it.
func TestOnlyTheDeclaredCheckDecidesItsRow(t *testing.T) {
	const (
		passed, failed, unverifiable = api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable
		verified, failure            = string(api.VerificationDecisionVerified), string(api.VerificationDecisionFailed)
		check                        = "external -- /bin/sh -c 'grep -q good input.txt'"
		edit                         = "external -- /bin/sh -c 'echo more >> other.txt'"
	)
	// flips ends with first the first time it runs and with then after that.
	flips := func(first, then string) string {
		return "external -- /bin/sh -c 'if [ -e \"$TMPDIR/ran\" ]; then exit " + then + "; fi; : > \"$TMPDIR/ran\"; exit " + first + "'"
	}
	for _, c := range []struct {
		name, checker, program, outcome, decision string
		related, changed                          bool
	}{
		{name: "alone", program: "verify ROW", outcome: passed, decision: verified},
		{name: "piped", program: "CHECK | verify ROW", outcome: passed, decision: verified},
		{name: "after a listing", program: "ls; CHECK | verify ROW", outcome: passed, decision: verified},
		{name: "another command", program: "printf ok | verify ROW", outcome: passed, related: true},
		{name: "another folder", program: "cd sub && CHECK | verify ROW", outcome: passed, related: true},
		{name: "another environment", program: "export GOFLAGS=-run=^$; CHECK | verify ROW", outcome: passed, related: true},
		{name: "a function of its own", program: "added() { :; }; CHECK | verify ROW", outcome: passed, related: true},
		{name: "prefix", program: "GOFLAGS=-run=^$ verify ROW", outcome: passed, related: true},
		{name: "own state for the check alone", program: "cd sub; export GOFLAGS=x; verify ROW", outcome: passed, decision: verified},
		{name: "several commands", checker: "cd sub && " + check, program: "verify ROW", outcome: passed, decision: verified},
		{name: "twice", program: "verify ROW; verify ROW", outcome: passed, decision: verified},
		{name: "passes, then fails", checker: flips("0", "4"), program: "verify ROW; verify ROW", outcome: failed, decision: failure},
		{name: "fails, then passes", checker: flips("4", "0"), program: "verify ROW; verify ROW", outcome: failed, decision: failure},
		{name: "piped, fails, then passes", checker: flips("4", "0"), program: "CHECK | verify ROW; CHECK | verify ROW", outcome: failed, decision: failure},
		{name: "first never reached", program: "false && verify ROW; verify ROW", outcome: passed, decision: verified},
		{name: "exact passes, related fails", program: "verify ROW; false | verify ROW", outcome: failed, related: true},
		{name: "files changed after it", program: "verify ROW; EDIT", outcome: passed, decision: verified},
		{name: "files changed before it", program: "EDIT; verify ROW", outcome: passed},
		{name: "files changed by it", checker: edit, program: "verify ROW", outcome: unverifiable, changed: true},
		{name: "files changed between two", program: "verify ROW; EDIT; verify ROW", outcome: unverifiable, changed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCheckFixture(t, "")
			for _, path := range []string{"input.txt", "sub/input.txt"} {
				testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(filepath.Join(f.Dir, path)), 0o755))
				testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(f.Dir, path), []byte("good\n"), 0o644))
			}
			ledger := f.AttachLedger(t, sourceledger.Timing{})
			checker := cmp.Or(c.checker, check)
			row := f.declareObjective(t, ledger, checker)
			result := f.check(t, strings.NewReplacer("ROW", row, "CHECK", checker, "EDIT", edit).Replace(c.program))
			got := result.Verification
			if got == nil || got.ObjectiveID != row || result.Outcome != c.outcome || got.Decision != c.decision {
				t.Fatalf("outcome %q verification %+v", result.Outcome, got)
			}
			if (got.RunDisposition == string(api.VerificationRunDispositionRelated)) != c.related || got.SourceChanged != c.changed {
				t.Errorf("verification %+v", got)
			}
			if f.out.Facts.HasCode(policycode.VerifyRunRelated) != c.related {
				t.Errorf("facts %+v", f.out.Facts)
			}
			after, _ := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			if run := f.out.SourceRun; run == nil || (run.SourceRevision == "") != c.changed || (run.SourceRevision != after) != (c.changed || c.name == "files changed after it") {
				t.Errorf("run %+v, files now %q", run, after)
			}
		})
	}
}

// A record names one command, one folder and one verdict, so checks that ran in
// different folders or loop rounds are recorded as the program that ran them all.
func TestChecksThatDifferAreRecordedAsTheirWholeProgram(t *testing.T) {
	const declared = "test -d sub"
	for _, tc := range []struct{ source, command, cwd, verdict string }{
		{declared + " | verify; verify", declared, ".", api.SourceVerdictPassed},
		{"cd sub; " + declared + " | verify", declared, "sub", api.SourceVerdictFailed},
		{"cd sub; " + declared + " | verify; cd ..; verify", "", ".", api.SourceVerdictFailed},
		{"verify; cd sub; " + declared + " | verify", "", ".", api.SourceVerdictFailed},
		{"cd sub; X=1; " + declared + " | verify", "", ".", api.SourceVerdictFailed},
		{"cd sub; printf ok | verify; cd ..; printf ok | verify", "", ".", api.SourceVerdictPassed},
		{"for d in sub no sub; do test -d $d | verify; done", "", ".", api.SourceVerdictFailed},
	} {
		f := newCheckFixture(t, declared)
		testutil.FailErr(t, "make folder", os.Mkdir(filepath.Join(f.Dir, "sub"), 0o755))
		f.check(t, tc.source)
		if run := f.out.SourceRun; run == nil || run.Command != cmp.Or(tc.command, tc.source) || run.Cwd != tc.cwd || run.Verdict != tc.verdict {
			t.Errorf("%s recorded %+v", tc.source, run)
		}
	}
}

// The project gate matches a run by its command, so a check that started in
// another state must not pass for the declared command.
func TestACheckInAnotherStateIsRecordedAsItsWholeProgram(t *testing.T) {
	const declared = "printf ok"
	for source, command := range map[string]string{
		"printf ok | verify":                 "printf ok",
		"export FLAGS=x; printf ok | verify": "export FLAGS=x; printf ok | verify",
		"FLAGS=x verify":                     "FLAGS=x verify",
		"export FLAGS=x; verify":             declared,
	} {
		f := newCheckFixture(t, declared)
		f.check(t, source)
		if run := f.out.SourceRun; run == nil || !run.IsCheck || run.Command != command || run.Verdict != api.SourceVerdictPassed {
			t.Errorf("%s recorded %+v", source, run)
		}
	}
}

func newVerdictFixture(t *testing.T, declared string) *checkFixture {
	t.Helper()
	f := &checkFixture{
		Fixture: programtest.New(t, programtest.Options{Tools: []string{"grep"}}),
		out:     &tools.ToolInvocationOut{},
	}
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(f.Dir, "file.txt"), []byte("alpha\nbeta\n"), 0o644))
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder, nil)
	testutil.FailErr(t, "create native search owners", err)
	literalOwners, err := literal.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder)
	testutil.FailErr(t, "create native literal owners", err)
	f.Runtime.Owners = func(_ tools.ToolContext, _ *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		grep := *searchOwners
		grep.Revisions.Memory, grep.Admission = memory, admission
		lit := literalOwners.ForProgram(memory)
		prepareSearch := func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := grep.Prepare(ctx, paths, dispatch, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			return command.NativePrepared{Mode: prepared.Mode(), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
		}
		prepareLit := func(_ context.Context, paths *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := lit.Prepare(paths, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			return command.NativePrepared{Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
		}
		return command.ProgramOwners{Natives: map[string]command.NativeOperation{
			"grep": {Tool: "grep", Prepare: prepareSearch},
			"rg":   {Tool: "grep", Prepare: prepareSearch},
			"head": {Tool: "read", Prepare: prepareLit},
			"cat":  {Tool: "read", Prepare: prepareLit},
		}}, nil
	}
	f.Runtime.DeclaredCommand = func(string) string { return declared }
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = f.out }
	return f
}

// TestProgramVerdictLostFailures verifies that a program fails iff its own
// status is nonzero or an unhandled failure inside it was lost (not dealt with
// by conditions/negation/&&/||, not a catalog "nothing found" comparison exit,
// and not a consumer-closed pipe).
func TestProgramVerdictLostFailures(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		status  int
		verdict string
	}{
		// Dealt with by the program: conditions, !, left side of && and ||.
		{
			name:    "test missing or fallback before check",
			source:  "test -f missing || external -- /bin/sh -c 'exit 0'; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "if grep condition before check",
			source:  "if grep -q absent file.txt; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "if external failing condition before check",
			source:  "if external -- /bin/sh -c 'exit 1'; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "negated grep and check",
			source:  "! grep -q TODO file.txt && printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "negated external and check",
			source:  "! external -- /bin/sh -c 'exit 1' && printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "while negated condition polling until ready before check",
			source:  "while ! test -f ready; do external -- /bin/sh -c ': > ready'; done; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "cmd or true before check",
			source:  "external -- /bin/sh -c 'exit 1' || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "failure inside function called in condition before check",
			source:  "f() { external -- /bin/sh -c 'exit 1'; }; if f; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "handled subshell before check",
			source:  "(external -- /bin/sh -c 'exit 1') || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "set -e with handled failure before check",
			source:  "set -e; external -- /bin/sh -c 'exit 1' || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Catalog "nothing found" comparison exits (status 1).
		{
			name:    "rg nothing found before check",
			source:  "rg TODO file.txt; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "grep nothing found before check",
			source:  "grep absent file.txt; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "piped grep nothing found before check",
			source:  "printf 'needle\\n' | grep absent; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Consumer-closed pipe and clean pipelines.
		{
			name:    "all stages succeed",
			source:  "true | cat; printf sep; true | cat",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "consumer closed early is not a failure",
			source:  "external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Mixed benign exits in front of a passing check.
		{
			name:    "mixed handled nothing-found and consumer-closed before check",
			source:  "test -f missing || true; rg TODO file.txt; external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Lost failures and nonzero program exits.
		{
			name:    "earlier pipeline failure masked by cat and later success",
			source:  "external -- /bin/sh -c 'exit 1' | cat; printf sep; true | cat",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "false or false still fails with nonzero status",
			source:  "false || false",
			status:  1,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "false or false before check loses right-hand failure",
			source:  "false || false; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled builtin false before check",
			source:  "false; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failure inside function called outside condition",
			source:  "f() { external -- /bin/sh -c 'exit 1'; true; }; f; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "function ending nonzero from handled child is itself unhandled",
			source:  "f() { false && true; }; f; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failure inside subshell whose last command passes",
			source:  "(external -- /bin/sh -c 'exit 1'; true); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failing subshell before check",
			source:  "(external -- /bin/sh -c 'exit 1'); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "subshell ending nonzero from handled child is itself unhandled",
			source:  "(false && true); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "loop body whose last round passes",
			source:  "for x in 1 0; do external -- /bin/sh -c \"exit $x\"; done; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "set -e exits on unhandled failure",
			source:  "set -e; external -- /bin/sh -c 'exit 1'; printf ok",
			status:  1,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "lost external failure piped into nothing-found grep",
			source:  "external -- /bin/sh -c 'exit 1' | grep absent; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "mixed benign exits plus one lost failure before check",
			source:  "test -f missing || true; rg TODO file.txt; external -- /bin/sh -c 'exit 1'; external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerdictFixture(t, c.source)
			raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": c.source},
				(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
			testutil.FailErr(t, "run "+c.name, err)
			var result command.ProgramOutcome
			testutil.FailErr(t, "decode "+c.name, json.Unmarshal([]byte(raw), &result))
			if result.Status != c.status {
				t.Fatalf("status = %d, want %d (result=%+v)", result.Status, c.status, result)
			}
			if result.Outcome != c.verdict {
				t.Errorf("outcome = %q, want %q (nonzero=%d omitted=%d)", result.Outcome, c.verdict, len(result.NonzeroExecutions), result.OmittedNonzeroExecutions)
			}
			if result.Verification == nil || result.Verification.Verdict != c.verdict {
				t.Errorf("verification = %+v, want verdict %q", result.Verification, c.verdict)
			}
			if run := f.out.SourceRun; run == nil || run.Verdict != c.verdict {
				t.Errorf("source run = %+v, want verdict %q", run, c.verdict)
			}
		})
	}
}

type signalingRuns struct {
	ch chan tools.SourceRunCapture
}

func (r *signalingRuns) RecordSourceRunEvidence(_ context.Context, _ string, _ *api.Session, tool string, run tools.SourceRunCapture) {
	if tool == "command" {
		r.ch <- run
	}
}

// TestDelayedVerificationHookDetachedJobs verifies that a detached & job's
// lost failure settles the program verdict as failed, while a handled failure
// or nothing-found exit inside a detached & job settles as passed.
func TestDelayedVerificationHookDetachedJobs(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		verdict string
	}{
		{
			name:    "detached job fails",
			source:  "external -- /bin/sh -c 'exit 1' & printf ok",
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "detached job handles its failure",
			source:  "(external -- /bin/sh -c 'exit 1' || true) & printf ok",
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "detached job with nothing-found search",
			source:  "(rg TODO file.txt; true) & printf ok",
			verdict: api.SourceVerdictPassed,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerdictFixture(t, c.source)
			runs := &signalingRuns{ch: make(chan tools.SourceRunCapture, 1)}
			f.Runtime.SourceRuns = runs
			raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": c.source},
				(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
			testutil.FailErr(t, "run "+c.name, err)
			var result command.ProgramOutcome
			testutil.FailErr(t, "decode "+c.name, json.Unmarshal([]byte(raw), &result))
			if result.Status != 0 {
				t.Fatalf("foreground status = %d, want 0", result.Status)
			}
			// Either the & job already finished before the foreground returned,
			// or it settles asynchronously through delayedVerificationHook.
			if f.out.SourceRun != nil {
				if f.out.SourceRun.Verdict != c.verdict {
					t.Fatalf("inline source run verdict = %q, want %q", f.out.SourceRun.Verdict, c.verdict)
				}
				return
			}
			select {
			case got := <-runs.ch:
				if got.Verdict != c.verdict {
					t.Fatalf("delayed source run verdict = %q, want %q (run=%+v)", got.Verdict, c.verdict, got)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for delayed verification settlement of %q", c.source)
			}
		})
	}
}
