//go:build darwin || linux

package toolhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func composedMutationEntry(t *testing.T) (*programtest.Fixture, *projectsource.SourceMutationService, *project.Project, *sourceledger.Store) {
	t.Helper()
	fixture := programtest.New(t, programtest.Options{})
	root := attachDurableRoot(t, fixture)
	runtime, err := NewRuntime(RuntimeConfig{ConfigRoot: configlayout.FindModuleRoot(), Catalog: extpackstest.StockCatalog(t), GitCommitRecords: t.TempDir()})
	testutil.FailErr(t, "compose production tool host", err)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock rejection guidance", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	runtime.Authority.ApplyGuidanceRejects(guidance.NewStaticRejectFormatter(hints))
	original := fixture.Runtime
	testutil.FailErr(t, "compose production program services", runtime.Commands.SetProgramServices(ProgramServices{Recorder: fixture.Recorder, Blobs: original.Blobs, Projector: original.Projector, Progress: original.Progress, Sessions: original.Sessions, Provenance: original.Provenance, SourceObserver: original.SourceObserver}))
	runtime.Commands.SetBackgroundRegistry(fixture.Background)
	fixture.Runtime, fixture.Boundary = runtime.Commands.programs(), runtime.Boundary
	ledger := sourceledger.New(fixture.Database, t.TempDir(), sourceledger.Timing{})
	service := projectsource.NewSourceMutationService(fixture.Database, ledger)
	t.Cleanup(func() { testutil.FailErr(t, "close source mutation service", service.Close()) })
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize scratch", err)
	fixture.Configure = func(tc *tools.ToolContext) {
		tc.Identity.Agent = "implement"
		tc.Identity.UserTurn = 1
		tc.Source.SourceLedger, tc.Source.SourceMutations = ledger, service
		tc.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk}
		tc.Source.Commands, tc.Source.GitMutations, tc.Source.Observations = ledger.Commands, ledger.Git, ledger.Inventory
		tc.Host.SessionScratchDir = scratch
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
	}
	p := &project.Project{ID: testdbseed.DefaultProjectID, Roots: []project.Root{{ID: "r1", ProjectID: testdbseed.DefaultProjectID, Path: root, IsPrimary: true}}}
	return fixture, service, p, ledger
}

// attachDurableRoot records the fixture's folder as the root of its project.
func attachDurableRoot(t *testing.T, fixture *programtest.Fixture) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(fixture.Dir)
	testutil.FailErr(t, "canonicalize root", err)
	fixture.Dir = root
	_, err = fixture.Database.ExecContext(t.Context(), `INSERT INTO project_roots (id,project_id,path,label,is_primary,added_at) VALUES ('r1',?,?,'root',1,?)`, testdbseed.DefaultProjectID, root, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "attach durable root", err)
	return root
}

// settledProgramOutcome decodes a command entry call's result to its settled
// program outcome, following a program that outlived its inline wait to its
// receipt, as an agent reading its handle would. The settlement is no longer
// delivered on the program's stderr, so the receipt is the only source of the
// final result after a join.
func settledProgramOutcome(t *testing.T, fixture *programtest.Fixture, raw string) command.ProgramOutcome {
	t.Helper()
	var running command.RunningProgramResult
	if json.Unmarshal([]byte(raw), &running) != nil || running.State != "running" || running.Handle == "" {
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(raw), &outcome))
		return outcome
	}
	_, _, err := fixture.Background.Lifecycle.Wait(t.Context(), fixture.Session, running.Handle)
	testutil.FailErr(t, "join the running program", err)
	result, err := fixture.Runtime.ReceiptResult(t.Context(), fixture.Session, running.ProgramID)
	testutil.FailErr(t, "read the program's settled receipt", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(result.Result), &outcome))
	return outcome
}

func runMutationEntryTree(t *testing.T, total int) {
	t.Helper()
	fixture, service, p, _ := composedMutationEntry(t)
	const buckets = 100
	for i := range total {
		dir := filepath.Join(fixture.Dir, "source", fmt.Sprintf("b%02d", i%buckets))
		testutil.FailErr(t, "create source bucket", os.MkdirAll(dir, 0o755))
		testutil.FailErr(t, "seed source file", os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%05d", i)), []byte("ok\n"), 0o644))
	}
	call := func(source string) {
		raw, err := fixture.Call(t, t.Context(), source)
		testutil.FailErr(t, "run production command entry", err)
		outcome := settledProgramOutcome(t, fixture, raw)
		if outcome.State != "completed" || outcome.Status != 0 {
			t.Fatalf("program %q result: %+v", source, outcome)
		}
	}
	call("cp -r source copied")
	var attributed, uncommitted, copyBlobs int
	testutil.FailErr(t, "count attributed copied files", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_effects WHERE path LIKE 'copied/%' AND entry_kind='file'`).Scan(&attributed))
	testutil.FailErr(t, "count uncommitted copy mutations", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_mutations WHERE status != 'committed'`).Scan(&uncommitted))
	testutil.FailErr(t, "count blobs after copy", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_blob_objects`).Scan(&copyBlobs))
	if attributed != total || uncommitted != 0 {
		t.Fatalf("copied files=%d uncommitted=%d want=%d/0", attributed, uncommitted, total)
	}
	copyState, err := service.History.State(t.Context(), p.ID)
	testutil.FailErr(t, "read history after copy", err)
	if copyState.Undo != nil {
		t.Fatalf("copy into new destination recorded recovery entry: %+v", copyState.Undo)
	}
	call("rm -rf copied")
	if _, err := os.Lstat(filepath.Join(fixture.Dir, "copied")); !os.IsNotExist(err) {
		t.Fatalf("removed tree still exists: %v", err)
	}
	slots, err := os.ReadDir(settingsoverlay.RecoveryDir(fixture.Dir))
	testutil.FailErr(t, "read recovery slots", err)
	if len(slots) != 1 {
		t.Fatalf("recovery slots=%d want=1", len(slots))
	}
	var deleteMutations, deleteEffects, deleteBlobs int
	testutil.FailErr(t, "count delete mutations", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_mutations WHERE kind='delete'`).Scan(&deleteMutations))
	testutil.FailErr(t, "count delete effects", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_effects WHERE op='delete'`).Scan(&deleteEffects))
	testutil.FailErr(t, "count blobs after delete", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_blob_objects`).Scan(&deleteBlobs))
	if deleteMutations != 1 || deleteEffects != 1 || deleteBlobs != copyBlobs {
		t.Fatalf("delete mutations=%d effects=%d blobs=%d want=1/1/%d", deleteMutations, deleteEffects, deleteBlobs, copyBlobs)
	}
	state, err := service.History.State(t.Context(), p.ID)
	testutil.FailErr(t, "read actual undo history", err)
	if state.Undo == nil || state.Undo.Path != "copied" {
		t.Fatalf("single tree undo missing: %+v", state)
	}
	_, err = service.Undo(t.Context(), uuid.NewString(), p, projectsource.SourceHistoryMutationRequest{ExpectedEntryID: state.Undo.ID})
	testutil.FailErr(t, "undo actual tree removal", err)
	restored := 0
	testutil.FailErr(t, "verify all restored files", filepath.WalkDir(filepath.Join(fixture.Dir, "copied"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		bytes, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(bytes) != "ok\n" {
			return fmt.Errorf("restored file bytes differ")
		}
		restored++
		return nil
	}))
	if restored != total {
		t.Fatalf("restored files=%d want=%d", restored, total)
	}
}

func TestComposedMutationEntryCopyRemoveUndo(t *testing.T) {
	runMutationEntryTree(t, 10)
}

func TestComposedRecursiveRemovalPreservesPolicyWithoutReviewer(t *testing.T) {
	fixture, _, _, _ := composedMutationEntry(t)
	setup := fixture.Configure
	fixture.Configure = func(tc *tools.ToolContext) { setup(tc); tc.Files.FileChangeReview = nil }
	testutil.FailErr(t, "create instruction directory", os.Mkdir(filepath.Join(fixture.Dir, "tree"), 0o755))
	path := filepath.Join(fixture.Dir, "tree", "AGENTS.md")
	testutil.FailErr(t, "seed instructions", os.WriteFile(path, []byte("instructions"), 0o644))
	raw, err := fixture.Call(t, t.Context(), "rm -rf tree")
	testutil.FailErr(t, "run actual command entry", err)
	outcome := settledProgramOutcome(t, fixture, raw)
	if outcome.StopCode != "FILE_CHANGE_APPROVAL_UNAVAILABLE" || outcome.CompletedEffects != 0 {
		t.Fatalf("policy refusal lost: %+v", outcome)
	}
	if outcome.Refusal == nil || outcome.Refusal.Code != outcome.StopCode || outcome.Refusal.Feedback == "" {
		t.Fatalf("rendered policy refusal missing: %+v", outcome.Refusal)
	}
	t.Logf("rendered policy refusal: %s", outcome.Refusal.Feedback)
	content, err := os.ReadFile(path)
	testutil.FailErr(t, "read protected instructions", err)
	if string(content) != "instructions" {
		t.Fatalf("instructions changed: %q", content)
	}
}

func TestComposedCopySettlementFailureRetainsEveryAppliedPageAndUndo(t *testing.T) {
	fixture, service, p, ledger := composedMutationEntry(t)
	const total = 130
	const body = "original"
	testutil.FailErr(t, "create source", os.Mkdir(filepath.Join(fixture.Dir, "source"), 0o755))
	for i := range total {
		testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(fixture.Dir, "source", fmt.Sprintf("f%03d", i)), []byte(body), 0o644))
	}
	_, err := fixture.Database.ExecContext(t.Context(), `CREATE TRIGGER reject_later_copy_effect BEFORE INSERT ON source_effects
WHEN NEW.entry_kind='file' AND NEW.path LIKE 'copied/%' AND EXISTS(SELECT 1 FROM source_effects WHERE entry_kind='file' AND path LIKE 'copied/%')
BEGIN SELECT RAISE(ABORT,'recording unavailable'); END`)
	testutil.FailErr(t, "inject partial ledger failure", err)
	raw, err := fixture.Call(t, t.Context(), "cp -r source copied")
	testutil.FailErr(t, "run production copy entry", err)
	outcome := settledProgramOutcome(t, fixture, raw)
	// The projection counts completed command children; file facts are checked below.
	if outcome.Status == 0 || outcome.CompletedEffects != 1 || outcome.UncertainEffects != 0 {
		t.Fatalf("settlement failure lost actual publications: %+v", outcome)
	}
	var applied, attributed int
	testutil.FailErr(t, "count durable applied facts", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_mutations WHERE status='file_applied'`).Scan(&applied))
	testutil.FailErr(t, "count rolled-back file attribution", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_effects WHERE entry_kind='file' AND path LIKE 'copied/%'`).Scan(&attributed))
	if applied != total || attributed != 0 {
		t.Fatalf("applied=%d attributed=%d", applied, attributed)
	}
	for i := range total {
		content, err := os.ReadFile(filepath.Join(fixture.Dir, "copied", fmt.Sprintf("f%03d", i)))
		testutil.FailErr(t, "read actual publication", err)
		if string(content) != body {
			t.Fatalf("published body=%q", content)
		}
	}
	later := filepath.Join(fixture.Dir, "copied", "f000")
	testutil.FailErr(t, "make post-publication edit", os.WriteFile(later, []byte("later"), 0o644))
	_, err = fixture.Database.ExecContext(t.Context(), `DROP TRIGGER reject_later_copy_effect`)
	testutil.FailErr(t, "restore ledger", err)
	restarted := projectsource.NewSourceMutationService(fixture.Database, ledger)
	t.Cleanup(func() { testutil.FailErr(t, "close restarted source service", restarted.Close()) })
	testutil.FailErr(t, "recover actual applied pages", restarted.Recover(t.Context()))
	testutil.FailErr(t, "count recovered attribution", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_effects WHERE entry_kind='file' AND path LIKE 'copied/%'`).Scan(&attributed))
	var originalVersions int
	testutil.FailErr(t, "count exact original versions", fixture.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_versions WHERE state='content' AND content_sha256=?`, textfile.SHA256([]byte(body))).Scan(&originalVersions))
	if attributed != total || originalVersions != total {
		t.Fatalf("recovered effects=%d original versions=%d", attributed, originalVersions)
	}
	content, err := os.ReadFile(later)
	testutil.FailErr(t, "read later edit", err)
	if string(content) != "later" {
		t.Fatalf("recovery replayed filesystem publication: %q", content)
	}
	raw, err = fixture.Call(t, t.Context(), "rm -rf copied")
	testutil.FailErr(t, "remove recovered tree", err)
	outcome = settledProgramOutcome(t, fixture, raw)
	if outcome.Status != 0 {
		t.Fatalf("removal after recovery failed: %s", raw)
	}
	state, err := service.History.State(t.Context(), p.ID)
	testutil.FailErr(t, "read actual Undo", err)
	if state.Undo == nil {
		t.Fatal("recovered copy removal has no Undo")
	}
	_, err = service.Undo(t.Context(), uuid.NewString(), p, projectsource.SourceHistoryMutationRequest{ExpectedEntryID: state.Undo.ID})
	testutil.FailErr(t, "Undo recovered tree removal", err)
	for i := range total {
		want := body
		if i == 0 {
			want = "later"
		}
		content, err := os.ReadFile(filepath.Join(fixture.Dir, "copied", fmt.Sprintf("f%03d", i)))
		testutil.FailErr(t, "read restored exact body", err)
		if string(content) != want {
			t.Fatalf("restored file %d=%q want=%q", i, content, want)
		}
	}
}

func TestComposedRecoveryAreaHiddenFromLsFindGrepSurveyFilesAndGitStatus(t *testing.T) {
	gittestsetup.Enable()
	fixture, _, p, _ := composedMutationEntry(t)
	call := func(source string) command.ProgramOutcome {
		t.Helper()
		raw, err := fixture.Call(t, t.Context(), source)
		testutil.FailErr(t, "run command "+source, err)
		return settledProgramOutcome(t, fixture, raw)
	}

	if out := call("git init"); out.State != "completed" || out.Status != 0 {
		t.Fatalf("git init failed: %+v", out)
	}
	const secretPayload = "moved-aside-secret-payload"
	testutil.FailErr(t, "write visible file", os.WriteFile(filepath.Join(fixture.Dir, "visible.txt"), []byte("visible\n"), 0o644))
	testutil.FailErr(t, "create secret dir", os.MkdirAll(filepath.Join(fixture.Dir, "secret"), 0o755))
	testutil.FailErr(t, "write secret file", os.WriteFile(filepath.Join(fixture.Dir, "secret", "token.txt"), []byte(secretPayload+"\n"), 0o644))

	if out := call("rm -rf secret"); out.State != "completed" || out.Status != 0 {
		t.Fatalf("rm -rf secret failed: %+v", out)
	}

	slots, err := os.ReadDir(settingsoverlay.RecoveryDir(fixture.Dir))
	testutil.FailErr(t, "read recovery dir", err)
	if len(slots) != 1 {
		t.Fatalf("recovery slots=%d, want 1", len(slots))
	}
	excludeBytes, err := os.ReadFile(filepath.Join(fixture.Dir, ".git", "info", "exclude"))
	testutil.FailErr(t, "read .git/info/exclude", err)
	if !strings.Contains(string(excludeBytes), settingsoverlay.RecoveryRelPath+"/") {
		t.Fatalf(".git/info/exclude=%q missing %s/", string(excludeBytes), settingsoverlay.RecoveryRelPath)
	}
	if _, err := os.Lstat(filepath.Join(fixture.Dir, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf(".gitignore should not be created: %v", err)
	}

	for _, cmd := range []string{"ls -la", "find .", "git status --porcelain"} {
		out := call(cmd)
		if out.State != "completed" || out.Status != 0 {
			t.Fatalf("%s failed: %+v", cmd, out)
		}
		combined := out.Stdout + "\n" + out.Stderr
		for _, forbidden := range []string{"recovery", "token.txt", secretPayload} {
			if strings.Contains(combined, forbidden) {
				t.Fatalf("%s leaked %q in output:\n%s", cmd, forbidden, combined)
			}
		}
		if !strings.Contains(out.Stdout, "visible.txt") {
			t.Fatalf("%s did not include visible.txt:\n%s", cmd, out.Stdout)
		}
	}

	if lsOverlay := call("ls -la .paintedwolf"); lsOverlay.State != "completed" || lsOverlay.Status == 0 || lsOverlay.Stdout != "" || strings.Contains(lsOverlay.Stderr, "recovery") {
		t.Fatalf("ls -la .paintedwolf should not expose recovery area: %+v", lsOverlay)
	}

	grepOut := call("grep -r " + secretPayload + " .")
	if grepOut.State != "completed" || grepOut.Status != 1 || grepOut.Stdout != "" {
		t.Fatalf("grep -r should find nothing (status 1, empty stdout), got: %+v", grepOut)
	}
	if strings.Contains(grepOut.Stderr, "recovery") || strings.Contains(grepOut.Stderr, secretPayload) {
		t.Fatalf("grep -r leaked recovery in stderr: %q", grepOut.Stderr)
	}

	rootListing, err := projectsource.BrowseProjectSource(p, "r1", "")
	testutil.FailErr(t, "browse root", err)
	for _, entry := range rootListing.Entries {
		if strings.Contains(entry.Name, "recovery") {
			t.Fatalf("Files root browse leaked recovery entry: %+v", entry)
		}
	}
	if _, err := projectsource.BrowseProjectSource(p, "r1", settingsoverlay.DirName()); !errors.Is(err, projectsource.ErrSourceNotFound) {
		t.Fatalf("Files .paintedwolf browse error=%v, want ErrSourceNotFound when recovery-only", err)
	}
	if _, err := projectsource.BrowseProjectSource(p, "r1", settingsoverlay.RecoveryRelPath); !errors.Is(err, projectsource.ErrSourceNotFound) {
		t.Fatalf("Files .paintedwolf/recovery browse error=%v, want ErrSourceNotFound", err)
	}

	for _, opts := range []sandbox.SurveyOptions{
		sandbox.HumanFilesSurveyOptions(),
		{IncludeHidden: true, IncludeEngineOverlay: true},
	} {
		sawVisible := false
		testutil.FailErr(t, "survey walk", sandbox.SurveyWalk(t.Context(), fixture.Dir, opts, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
			if entry.Rel == "visible.txt" {
				sawVisible = true
			}
			if strings.Contains(entry.Rel, "recovery") || strings.Contains(entry.Rel, "token.txt") {
				t.Fatalf("survey walk leaked %q", entry.Rel)
			}
			return sandbox.SurveyContinue, nil
		}))
		if !sawVisible {
			t.Fatalf("survey walk with opts %+v did not visit visible.txt", opts)
		}
	}
}

// An edit whose text is not in the file says how the file stands to the
// session's last reading, for every command that searches before it writes.
func TestAnUnmatchedEditSaysWhatChangedSinceTheLastRead(t *testing.T) {
	const (
		text  = "alpha\nbeta\ngamma\n"
		after = "alpha\nchanged\ngamma\n"
		patch = "--- a/notes.txt\n+++ b/notes.txt\n@@ -1,3 +1,3 @@\n alpha\n-missing\n+new\n gamma\n"
	)
	lists := []string{"unchanged_since_read", "changed_since_read", "read_not_recorded", "changed_by_person", "changed_by_agents", "changing_agents", "changed_by_self", "changed_by_programs"}
	named := []string{"notes.txt"}
	for _, edit := range []struct{ name, source string }{
		{"sed", "sed -i 's/missing/new/' notes.txt"},
		{"patch", "patch -p1 < change.diff"},
		{"git apply", "git apply change.diff"},
	} {
		for _, state := range []struct {
			name   string
			read   bool
			origin api.SourceChangeOrigin
			author string
			want   map[string][]string
		}{
			{name: "not read", want: map[string][]string{"read_not_recorded": named}},
			{name: "unchanged", read: true, want: map[string][]string{"unchanged_since_read": named}},
			{name: "not recorded change", read: true, author: "nobody", want: map[string][]string{"changed_since_read": named}},
			{name: "person", read: true, origin: api.SourceChangeOriginUser, want: map[string][]string{"changed_since_read": named, "changed_by_person": named}},
			{name: "other agent", read: true, origin: api.SourceChangeOriginAgent, author: "another", want: map[string][]string{"changed_since_read": named, "changed_by_agents": named, "changing_agents": {"Parser"}}},
			{name: "self", read: true, origin: api.SourceChangeOriginAgent, want: map[string][]string{"changed_since_read": named, "changed_by_self": named}},
			{name: "program", read: true, origin: api.SourceChangeOriginExternal, want: map[string][]string{"changed_since_read": named, "changed_by_programs": named}},
		} {
			t.Run(edit.name+"/"+state.name, func(t *testing.T) {
				fixture, _, _, ledger := composedMutationEntry(t)
				var out *tools.ToolInvocationOut
				configure := fixture.Configure
				fixture.Configure = func(tc *tools.ToolContext) {
					configure(tc)
					out = &tools.ToolInvocationOut{}
					tc.Effects.Out, tc.Source.History.Reads = out, fixture
				}
				path := filepath.Join(fixture.Dir, "notes.txt")
				testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(text), 0o600))
				testutil.FailErr(t, "seed patch", os.WriteFile(filepath.Join(fixture.Dir, "change.diff"), []byte(patch), 0o600))
				record := func(op api.SourceChangeOp, origin api.SourceChangeOrigin, session, label, before, content string) {
					t.Helper()
					in := sourceledger.RecordInput{
						RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "notes.txt", EntryKind: sourceledger.EntryKindFile},
						ProjectID:      testdbseed.DefaultProjectID, Op: op, Origin: origin, SessionID: session, ActorLabel: label,
						After: []byte(content), TS: time.Now().UTC(),
					}
					if before != "" {
						in.Before = []byte(before)
					}
					testutil.FailErr(t, "record version", ledger.Record(t.Context(), in))
				}
				record(api.SourceChangeOpCreate, api.SourceChangeOriginExternal, "", "", "", text)
				if state.read {
					_, err := fixture.Call(t, t.Context(), "cat notes.txt")
					testutil.FailErr(t, "read", err)
				}
				if state.origin != "" || state.author != "" {
					testutil.FailErr(t, "change file", os.WriteFile(path, []byte(after), 0o600))
				}
				if state.origin != "" {
					session, label := fixture.Session, ""
					switch {
					case state.author != "":
						session, label = state.author, "Parser"
						testdbseed.InsertSession(t, fixture.Database, session, testdbseed.DefaultProjectID)
					case state.origin != api.SourceChangeOriginAgent:
						session = ""
					}
					record(api.SourceChangeOpWrite, state.origin, session, label, text, after)
				}
				_, err := fixture.Call(t, t.Context(), edit.source)
				testutil.FailErr(t, "run edit", err)
				details := out.Facts.FeedbackFor(policycode.EditDidNotMatch).Details
				for _, key := range lists {
					got, _ := details[key].([]string)
					if !slices.Equal(got, state.want[key]) {
						t.Errorf("%s = %q, want %q", key, got, state.want[key])
					}
				}
				if got, _ := details["searched_all"].([]string); !slices.Equal(got, named) {
					t.Errorf("searched files = %q", got)
				}
			})
		}
	}
}

// A script over several files is meant to match in some of them. A miss says
// how much of each file was searched and whether the edit still changed it.
func TestAMissSaysWhatWasSearched(t *testing.T) {
	const patch = "--- a/c.txt\n+++ b/c.txt\n@@ -3 +3 @@\n-three\n+new\n@@ -4 +4 @@\n-one\n+new\n"
	type facts = map[string][]string
	lists := []string{"searched_all", "searched_part", "searched_reworked_text", "changed_by_this_edit"}
	for _, tc := range []struct {
		name, source string
		want         facts
	}{
		{"no file", "sed -i 's/missing/new/' a.txt b.txt", facts{"searched_all": {"a.txt", "b.txt"}}},
		{"one file matched", "sed -i 's/beta/new/' a.txt b.txt", nil},
		{"matched and unchanged", "sed -i 's/beta/beta/' b.txt", nil},
		{"line address", "sed -i '9d' a.txt", nil},
		{"search address", "sed -i '/missing/d' a.txt", facts{"searched_all": {"a.txt"}}},
		{"not an edit", "sed 's/missing/new/' a.txt", nil},
		{"text on another line", "sed -i '2s/three/new/' c.txt", facts{"searched_part": {"c.txt"}}},
		{"only line", "sed -i '1s/missing/new/' a.txt c.txt", facts{"searched_all": {"a.txt"}, "searched_part": {"c.txt"}}},
		{"changed by line", "sed -i '/missing/d;3d' c.txt", facts{"searched_all": {"c.txt"}, "changed_by_this_edit": {"c.txt"}}},
		{"changed first", "sed -i 'y/o/0/;s/one/new/' c.txt", facts{"searched_reworked_text": {"c.txt"}, "changed_by_this_edit": {"c.txt"}}},
		{"hunk after another", "patch -p1 < change.diff", facts{"searched_part": {"c.txt"}, "changed_by_this_edit": {"c.txt"}}},
		{"hunk tried only", "patch --dry-run -p1 < change.diff", facts{"searched_part": {"c.txt"}}},
		{"hunk refused", "git apply change.diff", facts{"searched_part": {"c.txt"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _, _, _ := composedMutationEntry(t)
			out := &tools.ToolInvocationOut{}
			configure := fixture.Configure
			fixture.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Effects.Out = out
			}
			for name, text := range map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n", "c.txt": "one\ntwo\nthree\n", "change.diff": patch} {
				testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(fixture.Dir, name), []byte(text), 0o600))
			}
			_, err := fixture.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, "run", err)
			details := out.Facts.FeedbackFor(policycode.EditDidNotMatch).Details
			for _, key := range lists {
				if got, _ := details[key].([]string); !slices.Equal(got, tc.want[key]) {
					t.Errorf("%s = %q, want %q", key, got, tc.want[key])
				}
			}
		})
	}
}

// unreadChange is a project whose session read a file, and what its last call
// reported.
type unreadChange struct {
	*programtest.Fixture
	ledger  *sourceledger.Store
	out     *tools.ToolInvocationOut
	windows openWindows
	docs    *stubEditorDocs
	// stop is the refusal that ended the last Python program.
	stop *toolrejection.ToolReject
	// onRead runs when a command asks what the session last read of a file.
	onRead func(path string)
}

func (u *unreadChange) DeliveredSources(ctx context.Context, session, root, path string) ([]toolcontract.SourcePin, error) {
	if u.onRead != nil {
		u.onRead(path)
	}
	return u.Fixture.DeliveredSources(ctx, session, root, path)
}

type openWindows []sourceledger.SessionWindow

func (w openWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow { return w }

func newUnreadChange(t *testing.T) *unreadChange {
	t.Helper()
	fixture, _, _, ledger := composedMutationEntry(t)
	u := &unreadChange{Fixture: fixture, ledger: ledger}
	configure := fixture.Configure
	fixture.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		u.out = &tools.ToolInvocationOut{}
		tc.Effects.Out, tc.Source.History.Reads, tc.Source.History.Windows = u.out, u, u.windows
		tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { u.stop = stop }
		if u.docs != nil {
			tc.Source.EditorDocuments = u.docs
		}
	}
	return u
}

func (u *unreadChange) write(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(u.Dir, name)
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte(text), 0o644))
}

func (u *unreadChange) text(name string) string {
	content, err := os.ReadFile(filepath.Join(u.Dir, name))
	if err != nil {
		return "gone"
	}
	return string(content)
}

// record writes a file and its version in the history.
func (u *unreadChange) record(t *testing.T, name string, origin api.SourceChangeOrigin, session, before, after string) {
	t.Helper()
	u.write(t, name, after)
	in := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: name, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, Op: api.SourceChangeOpCreate, Origin: origin, SessionID: session, ActorLabel: "Parser",
		After: []byte(after), TS: time.Now().UTC(),
	}
	if before != "" {
		in.Op, in.Before = api.SourceChangeOpWrite, []byte(before)
	}
	testutil.FailErr(t, "record version", u.ledger.Record(t.Context(), in))
}

// run runs a command, or Python code after "python: ".
func (u *unreadChange) run(t *testing.T, source string) command.ProgramOutcome {
	t.Helper()
	if code, ok := strings.CutPrefix(source, "python: "); ok {
		return u.python(t, code)
	}
	raw, err := u.Call(t, t.Context(), source)
	testutil.FailErr(t, "run program", err)
	return settledProgramOutcome(t, u.Fixture, raw)
}

func (u *unreadChange) python(t *testing.T, code string) command.ProgramOutcome {
	t.Helper()
	runner := u.Runtime.PortablePython.(*portablePythonRunner)
	if runner.Service() == nil {
		runner.SetService(bundledPythonService(t))
	}
	u.stop = nil
	raw, err := u.Invoke(t, t.Context(), "python", map[string]any{"code": code}, runner.Run)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		u.stop, err = reject, nil
	}
	testutil.FailErr(t, "run Python", err)
	out := command.ProgramOutcome{State: "completed"}
	if u.stop != nil {
		out.Refusal = &command.ProgramRefusal{Code: u.stop.Code.String(), Feedback: fmt.Sprintf("\n%v", u.stop.Data["change_text"])}
		return out
	}
	var response portablepython.ToolResponse
	testutil.FailErr(t, "decode the Python result", json.Unmarshal([]byte(raw), &response))
	out.Status, out.Stderr = response.ExitCode, response.Stderr
	return out
}

// ran reports whether a program did what it was asked.
func ran(outcome command.ProgramOutcome) bool {
	return outcome.State == "completed" && outcome.Status == 0 && outcome.Refusal == nil
}

func (u *unreadChange) notice() map[string]any {
	return u.out.Facts.FeedbackFor(policycode.UnreadChangeReplaced).Details
}

const (
	readText   = "one\ntwo\nthree\n"
	personText = "one\nPERSON\nthree\n"
)

// takingCommands each take the whole content of notes.txt away.
var takingCommands = map[string]string{
	"redirect": "printf 'agent\\n' > notes.txt",
	"heredoc":  "cat > notes.txt <<'X'\nagent\nX",
	"tee":      "printf 'agent\\n' | tee notes.txt",
	"cp":       "cp other.txt notes.txt",
	"mv":       "mv other.txt notes.txt",
	"rm":       "rm notes.txt",
	"python":   "python: open('notes.txt','w').write('agent\\n')",
	"unlink":   "python: import os; os.remove('notes.txt')",
	"rewrite":  "python: import os; open('notes.txt','w').write('agent\\n'); os.rename('notes.txt','moved.txt')",
}

// A change that the session did not read and somebody else made stays, until
// the answer has shown it. Then the same command runs.
func TestACommandStopsBeforeItTakesAnUnreadChangeAway(t *testing.T) {
	for _, author := range []struct {
		name string
		make func(*testing.T, *unreadChange)
	}{
		{"saved on disk", func(t *testing.T, u *unreadChange) { u.write(t, "notes.txt", personText) }},
		{"person", func(t *testing.T, u *unreadChange) {
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
		}},
		{"agent", func(t *testing.T, u *unreadChange) {
			testdbseed.InsertSession(t, u.Database, "another", testdbseed.DefaultProjectID)
			u.record(t, "notes.txt", api.SourceChangeOriginAgent, "another", readText, personText)
		}},
	} {
		for name, source := range takingCommands {
			if author.name != "saved on disk" && name != "redirect" && name != "rm" {
				continue
			}
			t.Run(author.name+"/"+name, func(t *testing.T) {
				u := newUnreadChange(t)
				u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
				u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
				u.run(t, "cat notes.txt")
				author.make(t, u)
				stopped := u.run(t, source)
				if stopped.Refusal == nil || stopped.Refusal.Code != policycode.FileChangeNotRead.String() || !strings.Contains(stopped.Refusal.Feedback, "\nPERSON") {
					t.Fatalf("the command did not show the change: %+v, %+v, file %q", stopped, stopped.Refusal, u.text("notes.txt"))
				}
				if got := u.text("notes.txt"); got != personText {
					t.Fatalf("the change is gone: %q", got)
				}
				if again := u.run(t, source); !ran(again) {
					t.Fatalf("the same command did not run after the change was shown: %+v %+v", again, again.Refusal)
				}
				if got := u.text("notes.txt"); got == personText {
					t.Fatal("the same command changed nothing")
				}
			})
		}
	}
}

// packed is a tar or zip file that holds the one file name.
func packed(t *testing.T, format, name, text string) string {
	t.Helper()
	var out bytes.Buffer
	if format == "zip" {
		archive := zip.NewWriter(&out)
		entry, err := archive.Create(name)
		testutil.FailErr(t, "add the file", err)
		_, err = entry.Write([]byte(text))
		testutil.FailErr(t, "write the file", err)
		testutil.FailErr(t, "close the archive", archive.Close())
		return out.String()
	}
	archive := tar.NewWriter(&out)
	testutil.FailErr(t, "add the file", archive.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(text))}))
	_, err := archive.Write([]byte(text))
	testutil.FailErr(t, "write the file", err)
	testutil.FailErr(t, "close the archive", archive.Close())
	return out.String()
}

// Unpacking over a file, a patch that renames onto it, a write beside open
// documents and a restored version take its content away as a redirect does.
func TestEveryWayToReplaceAFileStopsAtAnUnreadChange(t *testing.T) {
	restore := func(t *testing.T, u *unreadChange) *toolrejection.ToolReject {
		head, err := u.ledger.History.ResolveHead(t.Context(), testdbseed.DefaultProjectID, sourcebranch.Trunk, "r1", "notes.txt")
		testutil.FailErr(t, "find the file", err)
		recorded, err := u.ledger.History.QueryFileVersions(t.Context(), testdbseed.DefaultProjectID, head.FileID, 10, 0)
		testutil.FailErr(t, "find its versions", err)
		first := recorded.Versions[len(recorded.Versions)-1]
		_, err = u.Invoke(t, t.Context(), "restore_version", map[string]any{"path": "notes.txt", "version_id": first.ID}, (&native.RestoreVersionTool{Boundary: u.Boundary}).Run)
		if reject := toolrejection.AsToolReject(err); reject != nil {
			return reject
		}
		testutil.FailErr(t, "restore the version", err)
		return nil
	}
	rename := "diff --git a/other.txt b/notes.txt\nrename from other.txt\nrename to notes.txt\n--- a/other.txt\n+++ b/notes.txt\n@@ -1 +1 @@\n-agent\n+helper\n"
	for _, way := range []struct {
		name, source, file, content string
		documents                   bool
	}{
		{name: "unzip", source: "unzip -o -q a.zip", file: "a.zip", content: packed(t, "zip", "notes.txt", "agent\n")},
		{name: "tar", source: "tar -xf a.tar", file: "a.tar", content: packed(t, "tar", "notes.txt", "agent\n")},
		{name: "patch", source: "patch -p1 < rename.patch", file: "rename.patch", content: rename},
		{name: "tee beside documents", source: takingCommands["tee"], documents: true},
		{name: "restored version"},
	} {
		t.Run(way.name, func(t *testing.T) {
			u := newUnreadChange(t)
			if way.documents {
				u.docs = newStubEditorDocs()
			}
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
			if way.file != "" {
				u.write(t, way.file, way.content)
			}
			u.run(t, "cat notes.txt")
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, personText)
			take := func() (code, answer string) {
				if way.source == "" {
					if reject := restore(t, u); reject != nil {
						return reject.Code.String(), fmt.Sprintf("\n%v", reject.Data["change_text"])
					}
					return "", ""
				}
				out := u.run(t, way.source)
				if out.Refusal != nil {
					return out.Refusal.Code, out.Refusal.Feedback
				}
				if !ran(out) {
					t.Fatalf("the command failed: %+v", out)
				}
				return "", ""
			}
			if code, answer := take(); code != policycode.FileChangeNotRead.String() || !strings.Contains(answer, "\nPERSON") || u.text("notes.txt") != personText {
				t.Fatalf("the change was not shown: code %q, answer %q, file %q", code, answer, u.text("notes.txt"))
			}
			if way.source == "" {
				u.run(t, "cat notes.txt")
			}
			if code, answer := take(); code != "" || u.text("notes.txt") == personText {
				t.Fatalf("it did not go on after the change was shown: code %q, answer %q, file %q", code, answer, u.text("notes.txt"))
			}
		})
	}
}

// Work on content that the session knows, or never knew, goes on as in any shell.
func TestKnownAndUnknownFilesAreReplacedInSilence(t *testing.T) {
	for _, state := range []struct{ name, first, source string }{
		{"read", "cat notes.txt", "printf 'agent\\n' > notes.txt"},
		{"never read", "true", "printf 'agent\\n' > notes.txt"},
		{"own edit after the reading", "cat notes.txt; sed -i s/two/2/ notes.txt", "printf 'agent\\n' > notes.txt"},
		{"own text", "printf 'mine\\n' > notes.txt", "rm notes.txt; printf 'agent\\n' > notes.txt"},
		{"own copy", "cp other.txt notes.txt", "printf 'agent\\n' > notes.txt"},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "other\n")
			u.run(t, state.first)
			if out := u.run(t, state.source); !ran(out) || u.text("notes.txt") != "agent\n" || u.notice() != nil {
				t.Fatalf("outcome %+v, refusal %+v, text %q, notice %v", out, out.Refusal, u.text("notes.txt"), u.notice())
			}
		})
	}
}

// Commands that change a part of a file keep a change that nobody read.
func TestEditsKeepAnUnreadChange(t *testing.T) {
	for name, source := range map[string]string{"sed": "sed -i s/one/uno/ notes.txt", "append": "printf 'four\\n' >> notes.txt"} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			u.write(t, "notes.txt", personText)
			if out := u.run(t, source); !ran(out) || !strings.Contains(u.text("notes.txt"), "PERSON") || u.notice() != nil {
				t.Fatalf("outcome %+v, text %q, notice %v", out, u.text("notes.txt"), u.notice())
			}
		})
	}
}

// A change that the command itself read, or that the session's own running
// program may have made, goes away with a notice that leads back to it.
func TestAReplacedUnreadChangeIsReported(t *testing.T) {
	for _, state := range []struct {
		name, source, author string
		windows              openWindows
	}{
		{name: "sort in place", source: "sort -o notes.txt notes.txt", author: "changed_outside"},
		{name: "python reads first", source: "python: t=open('notes.txt').read(); open('notes.txt','w').write(t.lower())", author: "changed_outside"},
		{name: "own program runs", source: "printf 'agent\\n' > notes.txt", author: "changed_by_unknown", windows: openWindows{{}}},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			u.write(t, "notes.txt", personText)
			u.windows = state.windows
			if out := u.run(t, state.source); !ran(out) {
				t.Fatalf("outcome %+v %+v", out, out.Refusal)
			}
			details := u.notice()
			kept, _ := details["earlier_content"].([]string)
			if by, _ := details[state.author].([]string); !slices.Equal(by, []string{"notes.txt"}) || len(kept) != 1 {
				t.Fatalf("notice %v", details)
			}
		})
	}
}

// Lines of a change that is no text cannot be shown, so it stops nothing. The
// result always names the file.
func TestAnUnreadChangeThatIsNoTextIsReported(t *testing.T) {
	const picture = "one\x00\xff\xfePERSON"
	for taken, source := range map[string]string{"unread_replaced": takingCommands["redirect"], "unread_removed": takingCommands["rm"]} {
		t.Run(taken, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			u.record(t, "notes.txt", api.SourceChangeOriginUser, "", readText, picture)
			if out := u.run(t, source); !ran(out) || u.text("notes.txt") == picture {
				t.Fatalf("outcome %+v %+v, text %q", out, out.Refusal, u.text("notes.txt"))
			}
			details := u.notice()
			files, _ := details[taken].([]string)
			by, _ := details["changed_by_person"].([]string)
			if want := []string{"notes.txt"}; !slices.Equal(files, want) || !slices.Equal(by, want) {
				t.Fatalf("notice %v", details)
			}
		})
	}
}

// A plain rename takes the unread change along.
func TestARenameKeepsAnUnreadChange(t *testing.T) {
	u := newUnreadChange(t)
	u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
	u.run(t, "cat notes.txt")
	u.write(t, "notes.txt", personText)
	if out := u.run(t, "python: import os; os.rename('notes.txt','moved.txt')"); !ran(out) || u.text("moved.txt") != personText || u.notice() != nil {
		t.Fatalf("outcome %+v %+v, text %q, notice %v", out, out.Refusal, u.text("moved.txt"), u.notice())
	}
}

// A save that lands between two commands of one call is not read either.
func TestASaveBetweenTwoCommandsStopsTheSecond(t *testing.T) {
	u := newUnreadChange(t)
	u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
	u.record(t, "first.txt", api.SourceChangeOriginExternal, "", "", "first\n")
	u.run(t, "cat notes.txt")
	u.onRead = func(path string) {
		if path == "first.txt" {
			u.write(t, "notes.txt", personText)
		}
	}
	out := u.run(t, "printf 'x\\n' > first.txt; printf 'agent\\n' > notes.txt")
	if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.text("notes.txt") != personText || u.text("first.txt") != "x\n" {
		t.Fatalf("outcome %+v %+v, text %q", out, out.Refusal, u.text("notes.txt"))
	}
}

// Removing a folder is stopped by a change in any file that the session knows.
func TestAFolderRemovalStopsAtAnUnreadChange(t *testing.T) {
	u := newUnreadChange(t)
	for _, name := range []string{"src/a.txt", "src/deep/b.txt", "srcs/c.txt"} {
		u.record(t, name, api.SourceChangeOriginExternal, "", "", readText)
	}
	u.run(t, "cat src/deep/b.txt srcs/c.txt")
	u.write(t, "src/deep/b.txt", personText)
	u.write(t, "src/a.txt", personText)
	out := u.run(t, "rm -r src")
	if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.text("src/deep/b.txt") != personText || u.text("src/a.txt") != personText {
		t.Fatalf("outcome %+v %+v", out, out.Refusal)
	}
	if again := u.run(t, "rm -r src"); !ran(again) || u.text("src/a.txt") != "gone" {
		t.Fatalf("outcome %+v %+v", again, again.Refusal)
	}
}

// The recorded edit of a copy or a move over a file holds the text from before.
func TestAReplacedFileKeepsItsTextInTheRecord(t *testing.T) {
	for _, name := range []string{"cp", "mv", "rm", "redirect"} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
			if out := u.run(t, takingCommands[name]); !ran(out) {
				t.Fatalf("outcome %+v %+v", out, out.Refusal)
			}
			if !slices.ContainsFunc(u.out.FileEdits, func(edit api.FileEditSnapshot) bool { return edit.Before != nil && *edit.Before == readText }) {
				t.Fatalf("recorded edits %+v", u.out.FileEdits)
			}
		})
	}
}

// Text that the person types in an open document counts like a save: a command
// that takes it away stops until the session has seen it.
func TestTypedTextInAnOpenDocumentIsNotTakenAway(t *testing.T) {
	for name, source := range map[string]string{
		"redirect": takingCommands["redirect"], "cp": takingCommands["cp"], "rm": takingCommands["rm"], "mv": takingCommands["mv"],
	} {
		t.Run(name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.docs = newStubEditorDocs()
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.record(t, "other.txt", api.SourceChangeOriginExternal, "", "", "agent\n")
			u.docs.addOpen("r1", "notes.txt", filepath.Join(u.Dir, "notes.txt"), "doc", readText)
			u.run(t, "cat notes.txt")
			typed := u.docs.docs["r1/notes.txt"]
			typed.Text, typed.SHA256, typed.Revision, typed.IsItsFile = personText, textfile.SHA256([]byte(personText)), typed.Revision+1, false
			out := u.run(t, source)
			if out.Refusal == nil || out.Refusal.Code != policycode.FileChangeNotRead.String() || u.docs.docByPath("r1", "notes.txt").Text != personText {
				t.Fatalf("outcome %+v %+v, document %q", out, out.Refusal, u.docs.docByPath("r1", "notes.txt").Text)
			}
			if again := u.run(t, source); !ran(again) {
				t.Fatalf("the same command did not run after the text was shown: %+v %+v", again, again.Refusal)
			}
		})
	}
}
