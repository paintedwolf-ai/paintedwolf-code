package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	surveytools "github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestVersionFileEffectiveApprovalRulesAcrossAllSurfaces exercises a real
// *sandbox.Boundary and a real rule gate over *settings.ApprovalStore across shell, Python, and installed
// launch surfaces:
//   - unavailable approval rules fail closed on every surface,
//   - allowed rules materialize on every surface,
//   - real records/root deny and ask rules withhold on every surface (even after
//     a prior successful materialization), and
//   - path read-scope denial inside a visible root withholds on every surface.
func TestVersionFileEffectiveApprovalRulesAcrossAllSurfaces(t *testing.T) {
	// The caller of every tool puts the chat in the context.
	ctx := sandbox.WithSessionID(t.Context(), "s1")
	tmp := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(tmp, "state.db"))

	rootDir := filepath.Join(tmp, "repo")
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(filepath.Join(rootDir, "src", "allowed"), 0o755))
	outputDir := filepath.Join(tmp, "output")
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o755))

	now := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES ('p1', 'app', ?, ?)`,
		now.Format(time.RFC3339), now.Format(time.RFC3339))
	testutil.FailErr(t, "seed project", err)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES ('r1', 'p1', ?, 'app', 1, ?)`,
		rootDir, now.Format(time.RFC3339))
	testutil.FailErr(t, "seed root", err)

	ledgerStore := sourceledger.New(sqlDB, filepath.Join(tmp, "blobs"), sourceledger.Timing{})
	testutil.FailErr(t, "record allowed file", ledgerStore.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/allowed/a.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package allowed\n"), TS: now,
	}))
	testutil.FailErr(t, "record secret file", ledgerStore.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/secret.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package secret\n"), TS: now.Add(time.Second),
	}))

	var picture bytes.Buffer
	testutil.FailErr(t, "encode picture", png.Encode(&picture, image.NewGray(image.Rect(0, 0, 3, 2))))
	for _, path := range []string{"src/allowed/view.png", "src/view.png"} {
		testutil.FailErr(t, "record picture", ledgerStore.Record(ctx, sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: path, EntryKind: sourceledger.EntryKindFile},
			ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
			After: picture.Bytes(), TS: now,
		}))
	}

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID: "p1",
			SessionID: "s1",
			Agent:     "default",
		},
		Host: tools.InvocationHost{
			SessionOutputDir: outputDir,
		},
		Source: tools.InvocationSource{
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "app", Path: rootDir, IsPrimary: true},
			},
			History: tools.SourceHistory{
				Files:      ledgerStore.History,
				Comparison: ledgerStore.Comparisons,
				Git:        ledgerStore.Git,
				Authorship: ledgerStore.Walk,
			},
		},
	}

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
		ID:        "default",
		ReadGlobs: []string{"src/allowed/**"},
	}})

	const allowedVersionPath = "@output/versions/head/app/src/allowed/a.go"
	const deniedVersionPath = "@output/versions/head/app/src/secret.go"

	assertRecordsUnavailable := func(surface string, err error) {
		t.Helper()
		var tr *toolrejection.ToolReject
		if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
			t.Fatalf("%s: expected COMMAND_RECORDS_NOT_AVAILABLE, got %v", surface, err)
		}
	}

	pyMat := func(ctx context.Context, guestPath string) error {
		return versionFileMaterializer(boundary, tc)(ctx, strings.TrimPrefix(guestPath, "@output/"))
	}
	assertWithheld := func() {
		t.Helper()
		_, err := projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
		assertRecordsUnavailable("shell", err)
		assertRecordsUnavailable("python", pyMat(ctx, allowedVersionPath))
		_, _, err = sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", allowedVersionPath})
		assertRecordsUnavailable("installed", err)
	}
	tc.Identity.Agent = "unknown"
	assertWithheld()
	tc.Identity.Agent = "default"

	_, _, err = sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", allowedVersionPath})
	assertRecordsUnavailable("installed/unavailable-rules", err)

	// 2. Bind the real approval rules the executor binds.
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())

	// 2a. Allowed: all three surfaces succeed for src/allowed/a.go,
	//     whether the path is typed or comes from a records row.
	for _, path := range []string{allowedVersionPath, filepath.Join(outputDir, "versions/head/app/src/allowed/a.go")} {
		resolved, err := projectpaths.ResolveRead(ctx, boundary, tc, path)
		testutil.FailErr(t, "shell "+path, err)
		if _, err := os.Stat(resolved.Abs); err != nil {
			t.Fatalf("shell materialized file missing: %v", err)
		}
		argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", path})
		testutil.FailErr(t, "installed "+path, err)
		_, err = os.Stat(argv[1])
		cleanup()
		if err != nil || argv[1] == path {
			t.Fatalf("installed program was given %q: %v", argv[1], err)
		}
	}
	testutil.FailErr(t, "python/allowed", pyMat(ctx, allowedVersionPath))

	_, err = projectpaths.ResolveRead(ctx, boundary, tc, deniedVersionPath)
	assertRuleRefusal := func(surface string, err error) {
		t.Helper()
		var refused *toolrejection.ToolReject
		if !errors.As(err, &refused) || refused.Code != policycode.SurveyPathEscape {
			t.Fatalf("%s: got %v, want the read rule's refusal", surface, err)
		}
	}
	assertRuleRefusal("shell/denied-path", err)
	err = pyMat(ctx, deniedVersionPath)
	assertRuleRefusal("python/denied-path", err)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("python/denied-path: got %v, want a permission error", err)
	}
	_, _, err = sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", deniedVersionPath})
	assertRuleRefusal("installed/denied-path", err)

	// 2c. The host's own tools open the path a records row returns, or say why not.
	summarizer := &surveytools.SummarizeTool{Boundary: boundary, Caps: summarize.DefaultCaps()}
	for _, tool := range []struct {
		name, allowed, denied, want string
		args                        map[string]any
		run                         tools.ToolHandler
	}{
		{"source_history", "src/allowed/a.go", "src/secret.go", `"op":"create"`, map[string]any{"mode": "effects"}, (&surveytools.SourceHistoryTool{Boundary: boundary}).Run},
		{"summarize", "src/allowed/a.go", "src/secret.go", "package allowed", map[string]any{"task": "explain"}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			path, _ := args["path"].(string)
			task, _ := args["task"].(string)
			res, _, err := summarizer.Summarize(ctx, surveytools.SummarizeRequest{Path: path, Task: task}, tc)
			if err != nil {
				return "", err
			}
			raw, err := json.Marshal(res)
			return string(raw), err
		}},
		{"view_image", "src/allowed/view.png", "src/view.png", `"width":3`, map[string]any{}, page.ViewImageHandler(page.ViewImageDeps{Boundary: boundary})},
	} {
		open := func(version, rel string) (string, error) {
			args := maps.Clone(tool.args)
			args["path"] = sourcerelations.VersionPath(outputDir, version, "app", rel)
			return tool.run(ctx, args, tc)
		}
		if out, err := open("head", tool.allowed); err != nil || !strings.Contains(out, tool.want) {
			t.Errorf("%s of a stored version = %s, %v, want %s", tool.name, out, err, tool.want)
		}
		_, err := open("head", tool.denied)
		assertRuleRefusal(tool.name+"/denied-path", err)
		var refused *toolrejection.ToolReject
		if _, err := open("gone", tool.allowed); !errors.As(err, &refused) {
			t.Errorf("%s of a version that is gone = %v, want the reason", tool.name, err)
		}
	}

	// A cached version still needs a profile that admits root records.
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "default", ReadGlobs: []string{"src/allowed/**"}, Records: []recordrelations.Kind{recordrelations.SessionKind}}}
	})
	assertWithheld()
}

func TestDatabaseBrokerUsesCurrentProfileForRootRecords(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "repo")
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(rootDir, 0o755))

	private := filepath.Join(tmp, "databases", "session")
	testutil.FailErr(t, "prepare databases dir", os.MkdirAll(private, 0o700))
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p1", Session: "s1", Actor: "agent"},
		Roots: []workspace.Root{{ID: "r1", Label: "app", Variable: "app", Authority: "one", Visible: true}},
	}}
	dir := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { _ = dir.Close() })
	frame, err := dir.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture workspace frame", err)

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID: "p1",
			SessionID: "s1",
			Agent:     "default",
		},
		Host: tools.InvocationHost{
			SessionOutputDir:    filepath.Join(tmp, "output"),
			Databases:           frame,
			RecordsApprovalGate: settings.NewRuleApprovalGate(nil, settingstest.EmptySources()),
		},
		Source: tools.InvocationSource{
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "app", Path: rootDir, IsPrimary: true},
			},
		},
	}

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
		ID: "default",
	}})
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	budget := projectpaths.DatabaseBudget{Memory: memory}

	openRootReach := func(label string) *recordrelations.Reach {
		t.Helper()
		broker, err := databaseBroker(ctx, tc, boundary, nil, memory, frame, sourceparse.New(), budget, label, false)
		testutil.FailErr(t, label+" databaseBroker", err)
		lease, err := broker.Open(ctx, filepath.Join(projectpaths.DatabaseDir(tc), "app.db"), true)
		testutil.FailErr(t, label+" open root db", err)
		t.Cleanup(func() {
			if lease.Close != nil {
				_ = lease.Close()
			}
		})
		if lease.Reach == nil {
			t.Fatalf("%s: lease.Reach must never be nil (nil skips enforcement)", label)
		}
		return lease.Reach
	}

	if allowed, _ := openRootReach("before").CanReadObject("source_changes", true); !allowed {
		t.Fatal("profile withheld an allowed root relation")
	}
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "default", Records: []recordrelations.Kind{recordrelations.SessionKind}}}
	})
	if allowed, _ := openRootReach("after").CanReadObject("source_changes", true); allowed {
		t.Fatal("profile failed to withhold root records")
	}
}

// Python opens the path a records row returns, and learns why it cannot.
func TestPythonOpensAStoredVersionOrLearnsWhy(t *testing.T) {
	imageDir := strings.TrimSpace(os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR"))
	if imageDir == "" {
		t.Skip("PW_PORTABLE_PYTHON_IMAGE_DIR not set; the guest needs the staged image")
	}
	ctx := t.Context()
	tmp := t.TempDir()
	rootDir, outputDir := filepath.Join(tmp, "repo"), filepath.Join(tmp, "output")
	for _, dir := range []string{rootDir, outputDir} {
		testutil.FailErr(t, "make directory", os.MkdirAll(dir, 0o755))
	}
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(tmp, "state.db"))
	testdbseed.InsertSession(t, sqlDB, "s1", testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "r1", rootDir)
	ledger := sourceledger.New(sqlDB, filepath.Join(tmp, "blobs"), sourceledger.Timing{})
	for _, name := range []string{"a.go", "secret.go"} {
		testutil.FailErr(t, "record file", ledger.Record(ctx, sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: name, EntryKind: sourceledger.EntryKindFile},
			ProjectID:      testdbseed.DefaultProjectID, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
			After: []byte("package kept\n"), TS: time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC),
		}))
	}
	rules, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "approvals.yaml"))
	testutil.FailErr(t, "approval store", err)

	svc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: imageDir, Backend: pythonruntime.BackendWazeroCompiler, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "python service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	runner := &portablePythonRunner{}
	runner.SetService(svc)
	runner.boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "default", Tools: map[string]bool{"python": true}, ReadGlobs: []string{"a.go"}}})

	run := func(code string) (string, guidance.ToolResultFacts) {
		t.Helper()
		out := &tools.ToolInvocationOut{}
		raw, err := runner.Run(ctx, map[string]any{"code": code}, tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", Agent: "default", ToolCallID: "call-1"},
			Host: tools.InvocationHost{
				SessionOutputDir: outputDir, SessionScratchDir: t.TempDir(),
				RecordsApprovalGate: settings.NewRuleApprovalGate(rules, settingstest.EmptySources()),
			},
			Source: tools.InvocationSource{
				ActiveRootID: "r1", SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				Roots:   []projectroot.RootRef{{ID: "r1", Label: "app", Variable: "app", Path: rootDir, IsPrimary: true}},
				History: tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git},
			},
			Effects: tools.InvocationEffects{Out: out},
		})
		testutil.FailErr(t, "run python", err)
		return raw, out.Facts
	}
	open := func(version, name string) string {
		path := sourcerelations.VersionPath(outputDir, version, "app", name)
		return "try:\n    print(open(" + strconv.Quote(path) + ").read())\nexcept PermissionError:\n    print('refused')\n"
	}
	raw, facts := run(open("head", "a.go"))
	if facts.LostVersion != nil || !strings.Contains(raw, "package kept") {
		t.Fatalf("a retained version read %s, reported lost: %+v", raw, facts.LostVersion)
	}
	if raw, _ := run(open("head", "secret.go")); !strings.Contains(raw, "refused") || strings.Contains(raw, "package kept") {
		t.Fatalf("a version of a file the rules withhold read %s, want a permission error", raw)
	}
	want := &guidance.LostVersion{Path: "a.go", VersionPath: sourcerelations.VersionPath(outputDir, "gone", "app", "a.go")}
	if _, facts := run(open("gone", "a.go")); !reflect.DeepEqual(facts.LostVersion, want) {
		t.Fatalf("lost version = %+v, want %+v", facts.LostVersion, want)
	}
}

// versionedFixture records the commands' own file changes in a real ledger and
// serves them as the root's source relations.
func versionedFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"root"})
	ledger := f.AttachLedger(t, sourceledger.Timing{})
	// A chat's changes are counted from its start.
	testutil.FailErr(t, "start of the chat", ledger.Checkpoints.EnsureSessionStart(t.Context(), testdbseed.DefaultProjectID, f.Session))
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.SourceLedger = ledger
		tc.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git}
		call := *tc
		branch, err := tc.SourceBranch("r1")
		testutil.FailErr(t, "source branch", err)
		tc.Host.RootRecordReaders = func(string, string) *recordrelations.Readers {
			readers := &recordrelations.Readers{}
			sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
				ProjectID: call.Identity.ProjectID, SessionID: call.Identity.SessionID,
				Root: call.Source.Roots[0], AllRoots: call.Source.Roots, Branch: branch,
				WorkspaceKind: call.Source.SourceWorkspaceKind, OutputDir: call.Host.SessionOutputDir, History: call.Source.History,
				Readable: func(context.Context) (func(string) bool, error) { return func(string) bool { return true }, nil },
			})
			return readers
		}
	}
	return f
}

func runVersioned(t *testing.T, f *programtest.Fixture, script string) command.ProgramOutcome {
	t.Helper()
	got := callComposedProgram(t, f, script)
	if got.Status != 0 || got.Refusal != nil {
		t.Fatalf("%s: status=%d stdout=%q stderr=%q refusal=%+v", script, got.Status, got.Stdout, got.Stderr, got.Refusal)
	}
	return got
}

// A path a row returns is the operand of the next program as it stands, whichever
// way it gets there. The answer is the file or the reason it cannot be read.
func TestCommandOpensTheVersionsItsQueryNames(t *testing.T) {
	f := versionedFixture(t)
	runVersioned(t, f, `printf 'one\ntwo\n' > a.txt; mkdir private; printf 'key\n' > private/secret.txt`)
	runVersioned(t, f, `printf 'one\nTWO\n' > a.txt`)
	column := func(relation, name, where string) string {
		return `v=$(sqlite3 "$db/root.db" "SELECT ` + name + ` FROM ` + relation + ` WHERE ` + where + ` LIMIT 1"); `
	}
	rows := []struct{ name, set, want string }{
		{"version_path", column("source_changes", "version_path", "path = 'a.txt' ORDER BY seq"), "one\ntwo\n"},
		{"parent_version_path", column("source_changes", "parent_version_path", "path = 'a.txt' ORDER BY seq DESC"), "one\ntwo\n"},
		{"head_path", column("source_files", "head_path", "path = 'a.txt'"), "one\nTWO\n"},
		{"typed", `v="$output/versions/head/root/a.txt"; `, "one\nTWO\n"},
	}
	ways := map[string]string{
		"argument":          `cat "$v"`,
		"redirect":          `cat < "$v"`,
		"xargs":             `printf '%s\n' "$v" | xargs cat`,
		"installed program": `external -- /bin/cat "$v"`,
		"installed, xargs":  `printf '%s\n' "$v" | xargs external -- /bin/cat`,
	}
	for _, row := range rows {
		for way, open := range ways {
			if got := callComposedProgram(t, f, row.set+open); got.Stdout != row.want || got.Status != 0 {
				t.Errorf("%s, %s: status=%d stdout=%q stderr=%q refusal=%+v, want %q", row.name, way, got.Status, got.Stdout, got.Stderr, got.Refusal, row.want)
			}
		}
	}
	first := rows[0].set
	diff := callComposedProgram(t, f, first+`diff "$v" a.txt`)
	if diff.Status != 1 || !strings.Contains(diff.Stdout, "two\n") || !strings.Contains(diff.Stdout, "TWO\n") {
		t.Errorf("diff of a version and the working file: status=%d stdout=%q stderr=%q", diff.Status, diff.Stdout, diff.Stderr)
	}

	id := strings.TrimSpace(runVersioned(t, f, column("source_changes", "version_id", "path = 'a.txt' ORDER BY seq")+`echo "$v"`).Stdout)
	restore := &native.RestoreVersionTool{Boundary: f.Boundary}
	raw, err := f.Invoke(t, t.Context(), "restore_version", map[string]any{"path": "a.txt", "version_id": id}, restore.Run)
	testutil.FailErr(t, "restore version "+id, err)
	restored, err := os.ReadFile(filepath.Join(f.Dir, "a.txt"))
	testutil.FailErr(t, "read restored file", err)
	if string(restored) != "one\ntwo\n" {
		t.Errorf("restored %q, want the first version (%s)", restored, raw)
	}

	var out *tools.ToolInvocationOut
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		out = &tools.ToolInvocationOut{}
		tc.Effects.Out = out
	}
	refused := func(name, set string) {
		t.Helper()
		for way, open := range ways {
			got := callComposedProgram(t, f, set+open)
			if got.Status == 0 || got.StopCode == "" && out.Facts.LostVersion == nil || strings.Contains(got.Stdout, "key") {
				t.Errorf("%s, %s: status=%d stop=%q stdout=%q stderr=%q, want the reason", name, way, got.Status, got.StopCode, got.Stdout, got.Stderr)
			}
		}
	}
	refused("not retained", `v="$output/versions/gone/root/a.txt"; `)
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)
	testutil.FailErr(t, "compile profile effects", err)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, ReadGlobs: []string{"*"}, CommandEffects: effects}}
	})
	refused("not readable by rule", column("source_changes", "version_path", "path = 'private/secret.txt'"))
}

// The programs that change a mode or replace a file with a link record the
// class of what they did. A file that a link replaces is removed first, as a
// change of its own, so that it can be brought back.
func TestSourceChangesClassifyWhatTheProgramsDid(t *testing.T) {
	f := versionedFixture(t)
	runVersioned(t, f, `printf 'x\n' > a.txt; printf 'y\n' > b.txt`)
	runVersioned(t, f, `chmod 600 a.txt; ln -sf a.txt b.txt; mv a.txt c.txt; rm c.txt`)
	raw := runVersioned(t, f, `sqlite3 -json "$db/root.db" "SELECT path, from_path, change_class FROM source_changes ORDER BY seq"`).Stdout
	var rows []struct {
		Path  string `json:"path"`
		From  string `json:"from_path"`
		Class string `json:"change_class"`
	}
	testutil.FailErr(t, "decode changes "+raw, json.Unmarshal([]byte(raw), &rows))
	var got []string
	for _, row := range rows {
		got = append(got, row.Class+" "+row.Path)
	}
	want := "create a.txt|create b.txt|permission_change a.txt|delete b.txt|symlink_replace b.txt|rename c.txt|delete c.txt"
	if strings.Join(got, "|") != want {
		t.Errorf("classes %v, want %s", got, want)
	}
}
