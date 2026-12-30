package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVersionFileProfileAcrossAllSurfaces(t *testing.T) {
	ctx := t.Context()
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

	resolved, err := projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
	testutil.FailErr(t, "shell/allowed", err)
	if _, err := os.Stat(resolved.Abs); err != nil {
		t.Fatalf("shell materialized file missing: %v", err)
	}
	testutil.FailErr(t, "python/allowed", pyMat(ctx, allowedVersionPath))
	argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", allowedVersionPath})
	testutil.FailErr(t, "installed/allowed", err)
	if _, err := os.Stat(argv[1]); err != nil {
		cleanup()
		t.Fatalf("installed staged file missing: %v", err)
	}
	cleanup()

	_, err = projectpaths.ResolveRead(ctx, boundary, tc, deniedVersionPath)
	var deniedTR *toolrejection.ToolReject
	if !errors.As(err, &deniedTR) || deniedTR.Code != policycode.ReadPathNotFound {
		t.Fatalf("shell/denied-path: expected READ_PATH_NOT_FOUND, got %v", err)
	}
	if err := pyMat(ctx, deniedVersionPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("python/denied-path: expected os.ErrNotExist, got %v", err)
	}
	argvDenied, cleanupDenied, err := sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", deniedVersionPath})
	testutil.FailErr(t, "installed/denied-path stage", err)
	if _, statErr := os.Stat(argvDenied[1]); !os.IsNotExist(statErr) {
		cleanupDenied()
		t.Fatalf("installed/denied-path unexpectedly created staged file: %v", statErr)
	}
	cleanupDenied()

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

func TestPythonLearnsWhichVersionHasNoFile(t *testing.T) {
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
	testutil.FailErr(t, "record file", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package kept\n"), TS: time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC),
	}))
	rules, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "approvals.yaml"))
	testutil.FailErr(t, "approval store", err)

	svc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: imageDir, Backend: pythonruntime.BackendWazeroCompiler, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "python service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	runner := &portablePythonRunner{}
	runner.SetService(svc)
	runner.boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "default", Tools: map[string]bool{"python": true}, ReadGlobs: []string{"**"}}})

	run := func(code string) guidance.ToolResultFacts {
		t.Helper()
		out := &tools.ToolInvocationOut{}
		_, err := runner.Run(ctx, map[string]any{"code": code}, tools.ToolContext{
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
		return out.Facts
	}
	open := func(version string) string {
		return "import os\nprint(open(os.environ['output'] + '/versions/" + version + "/app/a.go').read())\n"
	}
	if got := run(open("head")).LostVersion; got != nil {
		t.Fatalf("a retained version was reported lost: %+v", got)
	}
	want := &guidance.LostVersion{Path: "a.go", VersionPath: "@output/versions/gone/app/a.go"}
	if got := run(open("gone")).LostVersion; !reflect.DeepEqual(got, want) {
		t.Fatalf("lost version = %+v, want %+v", got, want)
	}
}
