package command

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// changedFilesFixture is one recorded program with retained outputs, so its
// changed files take the production screening, retention and publication path.
type changedFilesFixture struct {
	rt      *ProgramRuntime
	outputs *invocation.ProgramOutputRetention
	run     *programRun
	out     *tools.ToolInvocationOut
	appDir  string
	folders scratch.Directories
	session string
	scope   captureprojection.Scope
}

func newChangedFilesFixture(t *testing.T, session, programID string, contextWindow int) *changedFilesFixture {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	folders, err := scratch.New(cfg).Ensure(session)
	testutil.FailErr(t, "ensure session folders", err)
	ctx := t.Context()

	database := testdbfixture.Open(t, session+".db")
	testdbseed.InsertWorkflowRun(t, database, "run-"+session, session, testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(database)
	blobs := blobstore.Store{Root: t.TempDir()}
	rt := &ProgramRuntime{Recorder: recorder, Blobs: blobs, Projector: captureprojection.New(&secretmatch.Matcher{}, nil)}

	appDir := resolvedTempDir(t)
	out := &tools.ToolInvocationOut{}
	t.Cleanup(func() { _ = out.CloseChangedFilesSpool() })
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: session},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
		Host:     tools.InvocationHost{ModelContextWindow: contextWindow, SessionScratchDir: folders.Scratch, SessionOutputDir: folders.Output},
		Effects:  tools.InvocationEffects{Out: out},
	}

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "NewProgramMemory", err)
	contract, _ := toolcontract.Lookup("command")
	parent, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: session, ToolCallID: "call-" + session, ToolName: "command",
		Args: map[string]any{"command": "touch"}, Contract: contract,
	})
	testutil.FailErr(t, "recorder.Begin", err)
	digest := strings.Repeat("a", 64)
	source := "output:program-source:" + programID
	testutil.FailErr(t, "recorder.BeginProgram", recorder.BeginProgram(ctx, toolcontract.ProgramStart{
		Version: toolcontract.ProgramVersion{
			ProgramID: programID, ParentReceiptID: parent.ID, RootExecutionID: "00000000-0000-0000-0000-0000000000ff",
			LanguageVersion: toolcontract.LanguageVersion, CatalogDigest: toolcontract.LanguageCatalogDigest(),
			SourceUnitID: "submitted", SourceDigest: digest, SourceReference: source,
		},
		PlanReference: "output:validated-plan", SourceExact: true, SyntaxValidated: true,
		Sources: []toolcontract.ProgramSource{{
			UnitID:          "submitted",
			Pin:             toolcontract.SourcePin{SourceID: "submitted-program", Revision: digest, Representation: toolcontract.UTF8SourceBytes, SHA256: digest, EndByte: 5},
			DetailReference: source,
		}},
		Nodes: []toolcontract.ProgramNode{{ID: "node-1", SourceUnitID: "submitted", Span: toolcontract.SourceSpan{StartByte: 0, EndByte: 5, Line: 1, Column: 1}}},
	}))
	outputs, err := invocation.NewProgramOutputRetention(ctx, recorder, blobs, session, rt.sessionResources(session))
	testutil.FailErr(t, "NewProgramOutputRetention", err)
	testutil.FailErr(t, "outputs.Restore", outputs.Restore(ctx))
	t.Cleanup(func() { _ = outputs.Close(context.WithoutCancel(ctx)) })
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)

	return &changedFilesFixture{
		rt: rt, outputs: outputs, out: out, appDir: appDir, folders: folders, session: session,
		run:   &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: programID}}, memory: memory, catalog: catalog},
		scope: captureprojection.Scope{SessionID: session},
	}
}

func (f *changedFilesFixture) record(t *testing.T, rel string) {
	abs := filepath.Join(f.appDir, filepath.FromSlash(rel))
	f.run.tc.RecordSourcePath(abs, api.NavigationEntryKindFile)
	f.run.tc.RecordChangedFile(t.Context(), abs)
}

// retain screens and retains the list, then publishes the program's outputs.
func (f *changedFilesFixture) retain(t *testing.T) changedFiles {
	t.Helper()
	files, err := f.rt.retainChangedFiles(t.Context(), f.run, f.outputs, f.scope)
	testutil.FailErr(t, "retainChangedFiles", err)
	testutil.FailErr(t, "materializeProgramOutputs", f.rt.materializeProgramOutputs(t.Context(), f.outputs, f.session, f.run.root.Identity.ProgramID, f.folders.Output))
	return files
}

func (f *changedFilesFixture) listFile() string {
	return filepath.Join(f.folders.Output, f.run.root.Identity.ProgramID+".effects")
}

func readEffectsList(t *testing.T, r interface{ Read([]byte) (int, error) }) []string {
	t.Helper()
	var paths []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		var entry string
		testutil.FailErr(t, "decode effects line", json.Unmarshal(scanner.Bytes(), &entry))
		paths = append(paths, entry)
	}
	testutil.FailErr(t, "scan effects list", scanner.Err())
	return paths
}

func TestChangedFilesOverflowListIsRetainedInFirstSeenOrderAndSessionScoped(t *testing.T) {
	const programID = "00000000-0000-0000-0000-000000000011"
	f := newChangedFilesFixture(t, "sess-overflow", programID, 16384)

	// More paths than the in-memory cap, a name with a literal newline, and
	// repeated post-cap writes interleaved with new post-cap paths.
	var wantAll []string
	for i := range tools.MaxChangedFiles {
		rel := fmt.Sprintf("nested/module-%04d/very-long-component-name-file-%04d.go", i, i)
		if i == 1 {
			rel = "nested/with\nnewline/file-001.go"
		}
		f.record(t, rel)
		wantAll = append(wantAll, rel)
	}
	postCap := make([]string, 9)
	for i := range postCap {
		postCap[i] = fmt.Sprintf("nested/postcap-%02d/very-long-component-name-post-%02d.go", i, i)
	}
	wantAll = append(wantAll, postCap...)
	for _, rel := range []string{
		postCap[0], postCap[1], postCap[0], postCap[2], wantAll[0], postCap[1], postCap[3], postCap[4],
		postCap[2], postCap[5], postCap[6], postCap[0], postCap[7], postCap[8], postCap[8], postCap[3],
	} {
		f.record(t, rel)
	}

	files := f.retain(t)
	if files.total != len(wantAll) || files.incomplete || files.listPath != "$output/"+programID+".effects" {
		t.Fatalf("retained list = total %d incomplete %v path %q, want %d complete at $output/%s.effects", files.total, files.incomplete, files.listPath, len(wantAll), programID)
	}
	fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: programID, DetailRef: "output:program-source:" + programID, State: "completed", ExecutedChildren: 1, CompletedEffects: len(wantAll)}, files)
	testutil.FailErr(t, "applyChangedFiles", err)
	if !fitted.ChangedFilesTruncated || fitted.ChangedFilesPath != files.listPath || len(fitted.ChangedFiles)+fitted.OmittedChangedFiles != len(wantAll) {
		t.Fatalf("receipt = %d inline + %d omitted at %q truncated %v, want %d at %q", len(fitted.ChangedFiles), fitted.OmittedChangedFiles, fitted.ChangedFilesPath, fitted.ChangedFilesTruncated, len(wantAll), files.listPath)
	}
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal receipt", err)
	if budget := CommandOutputBudget(f.run.tc.Host.ModelContextWindow); len(encoded) > budget {
		t.Fatalf("receipt %d bytes exceeds budget %d", len(encoded), budget)
	}
	if f.out.SourceContext == nil || !f.out.SourceContext.Truncated {
		t.Fatalf("overflow did not mark SourceContext truncated: %+v", f.out.SourceContext)
	}

	reads := projectpaths.NewReadSession(nil, f.run.tc)
	defer reads.Close()
	resolved, err := reads.Resolve(t.Context(), "@output/"+programID+".effects")
	testutil.FailErr(t, "resolve own effects list", err)
	file, err := reads.Open(t.Context(), resolved)
	testutil.FailErr(t, "open own effects list", err)
	got := readEffectsList(t, file)
	testutil.FailErr(t, "close effects list", file.Close())
	if !slices.Equal(got, wantAll) {
		t.Fatalf("effects list has %d entries, want %d in first-seen order", len(got), len(wantAll))
	}

	otherFolders, err := scratch.New(os.Getenv("LYCAON_CONFIG_DIR")).Ensure("sess-other")
	testutil.FailErr(t, "other session folders", err)
	other := f.run.tc
	other.Identity.SessionID = "sess-other"
	other.Host.SessionScratchDir, other.Host.SessionOutputDir = otherFolders.Scratch, otherFolders.Output
	otherReads := projectpaths.NewReadSession(nil, other)
	defer otherReads.Close()
	if _, err := otherReads.Resolve(t.Context(), f.listFile()); err == nil {
		t.Fatal("another session resolved this session's effects list")
	}

	// A truncated context binds no bare names, on the first page or past it.
	proj := &project.Project{ID: testdbseed.DefaultProjectID, Roots: []project.Root{{ID: "r1", Label: "app", Path: f.appDir, IsPrimary: true}}}
	reply := fmt.Sprintf("Updated `%s` and `%s`.", filepath.Base(wantAll[0]), filepath.Base(wantAll[len(wantAll)-1]))
	if refs := navigationref.BuildProjectPathReferences(proj, reply, f.out.SourceContext, "r1"); len(refs) != 0 {
		t.Fatalf("truncated context bound bare names: %+v", refs)
	}
}

func TestChangedFilesScreenSecretShapedPathsInlineAndInTheList(t *testing.T) {
	const programID = "00000000-0000-0000-0000-000000000012"
	secret := "sk-live-changed-file-secret-0123456789"
	f := newChangedFilesFixture(t, "sess-secret", programID, 16384)
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Name: "token", Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	f.rt.Projector = captureprojection.New(matcher, nil)

	// The secret lands both in the in-memory prefix and past the cap.
	f.record(t, "config/"+secret+"/first.env")
	for i := range tools.MaxChangedFiles {
		f.record(t, fmt.Sprintf("pkg-%04d/file.go", i))
	}
	f.record(t, "late/"+secret+".env")

	files := f.retain(t)
	if files.incomplete || files.listPath == "" || files.total != tools.MaxChangedFiles+2 {
		t.Fatalf("retained list = %+v, want a complete published list of %d", files, tools.MaxChangedFiles+2)
	}
	fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: programID, State: "completed", CompletedEffects: files.total}, files)
	testutil.FailErr(t, "applyChangedFiles", err)
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal receipt", err)
	if len(fitted.ChangedFiles) == 0 || !strings.HasPrefix(fitted.ChangedFiles[0], "config/") {
		t.Fatalf("receipt lost the screened first path: %v", fitted.ChangedFiles[:min(1, len(fitted.ChangedFiles))])
	}
	exposure.Absent(t, string(encoded), secret)
	list, err := os.ReadFile(f.listFile())
	testutil.FailErr(t, "read effects list", err)
	exposure.Absent(t, string(list), secret)
	if lines := strings.Count(string(list), "\n"); lines != files.total {
		t.Fatalf("effects list has %d lines, want %d", lines, files.total)
	}
}

func TestChangedFilesThatCannotBeListedWholeStateTheirPrefixWithoutAList(t *testing.T) {
	t.Run("recording lost paths", func(t *testing.T) {
		f := newChangedFilesFixture(t, "sess-incomplete", "00000000-0000-0000-0000-000000000013", 16384)
		f.out.ChangedFiles.Incomplete = true
		for i := range 20 {
			f.record(t, fmt.Sprintf("f-%02d.go", i))
		}
		f.out.ChangedFiles.Omitted = 5

		files := f.retain(t)
		fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: f.run.root.Identity.ProgramID, State: "completed", CompletedEffects: 25}, files)
		testutil.FailErr(t, "applyChangedFiles", err)
		if fitted.ChangedFilesPath != "" || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles != 5 || len(fitted.ChangedFiles) != 20 {
			t.Fatalf("receipt = %+v, want 20 inline, 5 omitted, truncated, no list", fitted)
		}
		if f.out.SourceContext == nil || !f.out.SourceContext.Truncated {
			t.Fatalf("expected SourceContext.Truncated, got %+v", f.out.SourceContext)
		}
		if _, err := os.Stat(f.listFile()); !os.IsNotExist(err) {
			t.Fatalf("an incomplete list was published: %v", err)
		}
	})

	t.Run("list exceeds the retained stream bound", func(t *testing.T) {
		f := newChangedFilesFixture(t, "sess-bounded", "00000000-0000-0000-0000-000000000014", 16384)
		var prefixBytes int
		for i := range tools.MaxChangedFiles + 64 {
			rel := fmt.Sprintf("dir-%04d/file-%04d.go", i, i)
			f.record(t, rel)
			if i < tools.MaxChangedFiles {
				prefixBytes += len(rel) + len(`""`) + 1
			}
		}
		// The bound holds the recorded prefix but not the whole list.
		f.run.catalog.Language.Limits = []toolcontract.ResourceLimit{{ID: "spill_bytes", Maximum: int64(prefixBytes + 16)}}

		files := f.retain(t)
		if !files.incomplete || files.listPath != "" || len(files.paths) != tools.MaxChangedFiles || files.total != tools.MaxChangedFiles+64 {
			t.Fatalf("bounded list = %d inline of %d, incomplete %v, path %q; want the whole prefix, a lower bound and no list", len(files.paths), files.total, files.incomplete, files.listPath)
		}
		if _, err := os.Stat(f.listFile()); !os.IsNotExist(err) {
			t.Fatalf("a bounded list was published: %v", err)
		}
	})
}
