package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

	// 2a. Allowed: all three surfaces succeed for src/allowed/a.go.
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

	// 2b. Path denied by real Boundary.AssertReadScope inside visible root:
	//     withheld across shell, Python, and installed launch.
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

	// 3. Real deny and ask rules in ApprovalStore withhold across ALL three surfaces
	//    even after the earlier successful materialization.
	for _, place := range rulePlaces(approvalStore, tc.ActiveRootPath()) {
		for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectDeny, settings.ApprovalEffectAsk} {
			surface := func(name string) string { return name + "/" + place.name + "/" + string(effect) }
			place.put(t, effect)

			_, err = projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
			assertRecordsUnavailable(surface("shell"), err)

			assertRecordsUnavailable(surface("python"), pyMat(ctx, allowedVersionPath))

			_, _, err = sourcerelations.StageExternalVersionArgs(ctx, boundary, tc, []string{"cat", allowedVersionPath})
			assertRecordsUnavailable(surface("installed"), err)
		}
		place.clear(t)
		_, err = projectpaths.ResolveRead(ctx, boundary, tc, allowedVersionPath)
		testutil.FailErr(t, "shell without the "+place.name+" rule", err)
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

	// 3. A deny rule on root denies SQL reads of source_changes, and an ask rule
	//    marks its kind as requiring approval.
	for _, place := range rulePlaces(approvalStore, rootDir) {
		place.put(t, settings.ApprovalEffectDeny)
		if allowed, _ := openRootReach(place.name+"-deny-rule").CanReadObject(string(recordrelations.SourceChanges), true); allowed {
			t.Fatalf("expected source_changes SQL read denied by the %s's records/root deny rule", place.name)
		}
		place.put(t, settings.ApprovalEffectAsk)
		if !openRootReach(place.name + "-ask-rule").NeedsApproval(recordrelations.RootKind) {
			t.Fatalf("expected RootKind NeedsApproval=true under the %s's records/root ask rule", place.name)
		}
		place.clear(t)
	}
}

// rulePlace is a file that a person writes approval rules in.
type rulePlace struct {
	name  string
	put   func(*testing.T, settings.ApprovalEffect)
	clear func(*testing.T)
}

// rulePlaces are the device's file and the project's own. put gives a place one
// rule about the root records.
func rulePlaces(store *settings.ApprovalStore, projectDir string) []rulePlace {
	path := settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameApprovals)
	return []rulePlace{{
		name: "device",
		put: func(t *testing.T, effect settings.ApprovalEffect) {
			testutil.FailErr(t, "put the device's rule", store.PutGlobal(settings.ApprovalConfig{
				Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryRecords, Pattern: "root", Effect: effect}},
			}))
		},
		clear: func(t *testing.T) {
			testutil.FailErr(t, "clear the device's rule", store.PutGlobal(settings.ApprovalConfig{}))
		},
	}, {
		name: "project",
		put: func(t *testing.T, effect settings.ApprovalEffect) {
			testutil.FailErr(t, "make the project's settings folder", os.MkdirAll(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "write the project's rule", os.WriteFile(path, []byte("rules:\n  - category: records\n    pattern: root\n    effect: "+string(effect)+"\n"), 0o600))
		},
		clear: func(t *testing.T) { testutil.FailErr(t, "remove the project's rule", os.Remove(path)) },
	}}
}
