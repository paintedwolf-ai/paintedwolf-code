package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	if got := run(open("head")).PythonLostVersion; got != nil {
		t.Fatalf("a retained version was reported lost: %+v", got)
	}
	want := &guidance.PythonLostVersion{Path: "a.go", VersionPath: filepath.Join(outputDir, "versions/gone/app/a.go")}
	if got := run(open("gone")).PythonLostVersion; !reflect.DeepEqual(got, want) {
		t.Fatalf("lost version = %+v, want %+v", got, want)
	}
}
