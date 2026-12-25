package toolhost

import (
	"bytes"
	"context"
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

	// 1. Without an approval gate every surface fails closed
	//    across shell, Python, and installed launch.
	_, err = projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
	assertRecordsUnavailable("shell/unavailable-rules", err)

	pyMat := func(ctx context.Context, guestPath string) error {
		return versionFileMaterializer(boundary, tc)(ctx, strings.TrimPrefix(guestPath, "@output/"))
	}
	assertRecordsUnavailable("python/unavailable-rules", pyMat(ctx, allowedVersionPath))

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

	// 2b. Path denied by real Boundary.AssertReadScope inside visible root:
	//     withheld across shell, Python, and installed launch.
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
		{"summarize", "src/allowed/a.go", "src/secret.go", "package allowed", map[string]any{"task": "explain"}, summarizer.Run},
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

	// 3. Real deny and ask rules in ApprovalStore withhold across ALL three surfaces
	//    even after the earlier successful materialization.
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectDeny, settings.ApprovalEffectAsk} {
		cfg := settings.ApprovalConfig{
			Rules: []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryRecords,
				Pattern:  "root",
				Effect:   effect,
			}},
		}
		testutil.FailErr(t, "put "+string(effect)+" rule", approvalStore.PutGlobal(cfg))

		_, err = projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
		assertRecordsUnavailable("shell/"+string(effect), err)

		assertRecordsUnavailable("python/"+string(effect), pyMat(ctx, allowedVersionPath))

		_, _, err = sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", allowedVersionPath})
		assertRecordsUnavailable("installed/"+string(effect), err)
	}
}

// TestDatabaseBrokerFailsClosedOnUnavailableApprovalRules verifies that normal
// SQL reads through databaseBroker fail closed on record relations when
// approval rule resolution is unavailable, and honor real deny/ask rules.
func TestDatabaseBrokerFailsClosedOnUnavailableApprovalRules(t *testing.T) {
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
			SessionOutputDir: filepath.Join(tmp, "output"),
			Databases:        frame,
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

	// 1. Without approval rules no database opens.
	if _, err := databaseBroker(ctx, tc, boundary, nil, memory, frame, sourceparse.New(), budget, "unavailable-rules", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("broker without approval rules = %v, want ErrUnavailable", err)
	}

	// 2. Bind the real approval rules the executor binds.
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())

	reachAllowed := openRootReach("allowed")
	if allowed, _ := reachAllowed.CanReadObject(string(recordrelations.SourceChanges), true); !allowed || reachAllowed.NeedsApproval(recordrelations.RootKind) {
		t.Fatalf("expected source_changes SQL read allowed with empty approval rules, got allowed=%v needsApproval=%v",
			allowed, reachAllowed.NeedsApproval(recordrelations.RootKind))
	}

	// 3. Real deny rule on root denies SQL reads of source_changes.
	testutil.FailErr(t, "put deny rule", approvalStore.PutGlobal(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryRecords,
			Pattern:  "root",
			Effect:   settings.ApprovalEffectDeny,
		}},
	}))
	reachDenied := openRootReach("deny-rule")
	if allowed, _ := reachDenied.CanReadObject(string(recordrelations.SourceChanges), true); allowed {
		t.Fatalf("expected source_changes SQL read denied by records/root deny rule")
	}

	// 4. Real ask rule on root marks RootKind as requiring approval.
	testutil.FailErr(t, "put ask rule", approvalStore.PutGlobal(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryRecords,
			Pattern:  "root",
			Effect:   settings.ApprovalEffectAsk,
		}},
	}))
	reachAsked := openRootReach("ask-rule")
	if !reachAsked.NeedsApproval(recordrelations.RootKind) {
		t.Fatalf("expected RootKind NeedsApproval=true under records/root ask rule")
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
