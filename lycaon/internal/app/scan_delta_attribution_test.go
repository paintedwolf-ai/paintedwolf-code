package app_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticDeltaRecipient struct {
	sessionID string
	sent      bool
}

func (s *staticDeltaRecipient) WorkspaceNotificationIDs(_ context.Context, _, _ string) ([]string, error) {
	if s.sent {
		return nil, nil
	}
	s.sent = true
	return []string{s.sessionID}, nil
}

type contentKeyedScanner struct {
	id       string
	byMarker map[string][]api.SecurityFinding
}

func (s *contentKeyedScanner) ID() string { return s.id }
func (s *contentKeyedScanner) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySecurity}
}
func (s *contentKeyedScanner) Available(context.Context) error { return nil }
func (s *contentKeyedScanner) Run(_ context.Context, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	raw, err := os.ReadFile(filepath.Join(req.ProjectDir, "a.go"))
	if err != nil {
		return nil, err
	}
	marker := strings.TrimSpace(string(raw))
	findings := append([]api.SecurityFinding(nil), s.byMarker[marker]...)
	return &scanoutput.Result{
		ScannedPaths: []string{"a.go"},
		Findings:     findings,
	}, nil
}

func TestRunnerDeltaNoticeMatchesFindingsByIdentityNotCounts(t *testing.T) {
	setupanchor.Install()

	findingX := findingstest.Finding("rule-x", api.FindingLevelHigh, "preexisting x", "a.go", 1)
	findingY := findingstest.Finding("rule-y", api.FindingLevelHigh, "known y", "a.go", 2)
	findingZ := findingstest.Finding("rule-z", api.FindingLevelHigh, "introduced z", "a.go", 3)
	findingF1 := findingstest.Finding("rule-f1", api.FindingLevelMedium, "fixed by edit f1", "a.go", 4)
	findingF2 := findingstest.Finding("rule-f2", api.FindingLevelLow, "ledger-only cleared f2", "a.go", 5)

	runScenario := func(
		t *testing.T,
		ledgerOpen []api.SecurityFinding,
		baseFindings []api.SecurityFinding,
		currentFindings []api.SecurityFinding,
	) string {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		database := testdbfixture.Open(t, "scan.db")
		store := scanbase.NewSQLStore(database)
		snapDir := t.TempDir()
		snapshots := sourcesnapshot.New(
			store.DB(),
			sourceblob.New(filepath.Join(snapDir, "content")),
			filepath.Join(snapDir, "observations.db"),
			backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
				backgroundwork.ResourceMetadata: {Total: 1},
				backgroundwork.ResourceIO:       {Total: 1},
				backgroundwork.ResourceCPU:      {Total: 1},
			}),
		)
		t.Cleanup(func() { _ = snapshots.Close() })
		root := t.TempDir()
		filePath := filepath.Join(root, "a.go")

		// Seed ledger open findings if requested, using a separate prior scan outside base comparison.
		if len(ledgerOpen) > 0 {
			seedJob := api.CodeScan{
				ID:            "seed-ledger",
				CanonicalPath: root,
				ScannerID:     "fixture",
				Status:        api.CodeScanStatusComplete,
				TargetKind:    api.ScanTargetPaths,
				TargetPaths:   []string{"a.go"},
				Findings:      ledgerOpen,
			}
			testutil.FailErr(t, "insert seed scan", store.Runs.Insert(ctx, seedJob, []string{"a.go"}, ""))
			testutil.FailErr(t, "record seed ledger findings", store.Findings.RecordFindingEvents(ctx, &seedJob, ledgerOpen, nil, seedJob.CreatedAt))
		}

		// Capture base snapshot with content marker "base" and cache its scan findings.
		testutil.FailErr(t, "write base file", os.WriteFile(filePath, []byte("base\n"), 0o600))
		baseSnap, err := snapshots.EnsurePath(ctx, root, sourcesnapshot.VerifyContent)
		testutil.FailErr(t, "capture base snapshot", err)
		baseEntries, err := snapshots.EntriesUnder(ctx, baseSnap.ID, root, ".")
		testutil.FailErr(t, "read base snapshot entries", err)
		if len(baseEntries) != 1 {
			t.Fatalf("expected 1 base entry, got %d", len(baseEntries))
		}
		testutil.FailErr(t, "cache base findings", store.Findings.SaveBlobFindings(ctx, "exec-fp", []scanbase.CachedFileResult{{
			ContentID: baseEntries[0].ContentID(),
			Path:      baseEntries[0].Path,
			Findings:  baseFindings,
		}}, time.Now().UTC()))

		// Capture current snapshot with content marker "current".
		testutil.FailErr(t, "write current file", os.WriteFile(filePath, []byte("current\n"), 0o600))
		curSnap, err := snapshots.EnsurePath(ctx, root, sourcesnapshot.VerifyContent)
		testutil.FailErr(t, "capture current snapshot", err)

		scanner := &contentKeyedScanner{
			id: "fixture",
			byMarker: map[string][]api.SecurityFinding{
				"base":    baseFindings,
				"current": currentFindings,
			},
		}
		ingester := &scanbase.IngesterImpl{Module: scancfg.DefaultModuleConfig()}
		runner := scanexecution.NewRunner(store, &scantest.MockRegistry{Scanner: scanner}, ingester, scancfg.DefaultRunnerConfig(), nil)
		runner.Snapshots = snapshots
		runner.DataDir = t.TempDir()

		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		rt.Anchors().Kicks().SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
		scans := &coordinatorcontrol.Scans{
			Runtime:  rt,
			Sessions: &staticDeltaRecipient{sessionID: "sess-1"},
		}
		runner.OnDeltaAttribution = func(cbCtx context.Context, completed api.CodeScan, delta scanexecution.DeltaAttribution) {
			if completed.Delta == nil || completed.Delta.Status != "complete" {
				t.Errorf("expected complete base comparison, got %+v", completed.Delta)
			}
			scans.DeltaAttribution(cbCtx, completed, coordinatorcontrol.ScanDeltaGroups{
				IntroducedByEdits: delta.IntroducedByEdits,
				NewlyRecorded:     delta.NewlyRecorded,
				FixedByEdits:      delta.FixedByEdits,
				Cleared:           delta.Cleared,
			})
			cancel()
		}

		testutil.FailErr(t, "insert delta scan", store.Runs.Insert(ctx, api.CodeScan{
			ID:                   "delta-scan",
			CanonicalPath:        root,
			Status:               api.CodeScanStatusPending,
			ScannerID:            "fixture",
			SourceSnapshotID:     curSnap.ID,
			SourceCaptureQuality: string(sourcesnapshot.CaptureExact),
			ExecutionFingerprint: "exec-fp",
			TargetKind:           api.ScanTargetPaths,
		}, []string{"a.go"}, baseSnap.ID))

		_ = runner.Run(ctx)

		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles: []sandbox.ToolProfile{{
				ID:    prompts.CoordinatorProfileID,
				Tools: map[string]bool{"scan_query": true},
			}},
		}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
		testutil.FailErr(t, "build prompt reader", err)
		if kickID := rt.Anchors().Kicks().TakePendingKickIDUnless("sess-1", nil); kickID == "" {
			t.Fatal("expected scan delta kick to be queued")
		}
		text, lease, ok, err := rt.Anchors().Kicks().RenderPendingNudge(t.Context(), "sess-1", kick.CoordinatorKickRenderContext{Reader: reader})
		testutil.FailErr(t, "render scan delta notice", err)
		if !ok {
			t.Fatal("expected pending scan delta notice")
		}
		rt.Anchors().Kicks().AckPendingNudge("sess-1", lease)
		return text
	}

	t.Run("equal counts with different findings does not blame edit for preexisting finding", func(t *testing.T) {
		// Ledger already knows Y (which the edit introduced); X was already in base but unrecorded in ledger.
		// Base delta has 1 introduced (Y); ledger has 1 newly recorded (X). Both counts are 1.
		got := runScenario(
			t,
			[]api.SecurityFinding{findingY},
			[]api.SecurityFinding{findingX},
			[]api.SecurityFinding{findingX, findingY},
		)
		if !strings.Contains(got, "Newly recorded (1):") || !strings.Contains(got, "rule-x") {
			t.Fatalf("expected rule-x under Newly recorded, got:\n%s", got)
		}
		if strings.Contains(got, "Introduced by recent edits") {
			t.Fatalf("must not blame recent edits for pre-existing rule-x when only counts match, got:\n%s", got)
		}
	})

	t.Run("two introduced by edit with one already known still attributes the other to edits", func(t *testing.T) {
		// Edit introduced Y and Z (count 2); ledger already knows Y so ledger sees only Z (count 1).
		got := runScenario(
			t,
			[]api.SecurityFinding{findingY},
			nil,
			[]api.SecurityFinding{findingY, findingZ},
		)
		if !strings.Contains(got, "Introduced by recent edits (1):") || !strings.Contains(got, "rule-z") {
			t.Fatalf("expected rule-z under Introduced by recent edits, got:\n%s", got)
		}
		if strings.Contains(got, "Newly recorded") {
			t.Fatalf("confirmed edit introduction rule-z must not be demoted to Newly recorded, got:\n%s", got)
		}
	})

	t.Run("mixed notice separates edit-attributed and ledger-only groups for introduced and fixed", func(t *testing.T) {
		// Base has X and F1; ledger has F1 and F2; current has X and Z.
		// Introduced: Z is introduced by edits, X is newly recorded.
		// Fixed: F1 is fixed by edits, F2 is cleared from ledger only.
		got := runScenario(
			t,
			[]api.SecurityFinding{findingF1, findingF2},
			[]api.SecurityFinding{findingX, findingF1},
			[]api.SecurityFinding{findingX, findingZ},
		)
		for _, want := range []string{
			"Introduced by recent edits (1):",
			"rule-z",
			"Newly recorded (1):",
			"rule-x",
			"Fixed by recent edits (1):",
			"rule-f1",
			"No longer reported (1):",
			"rule-f2",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("mixed notice missing %q:\n%s", want, got)
			}
		}
		if strings.Index(got, "rule-z") > strings.Index(got, "Newly recorded (1):") {
			t.Fatalf("rule-z must appear under Introduced by recent edits, got:\n%s", got)
		}
		if strings.Index(got, "rule-x") < strings.Index(got, "Newly recorded (1):") {
			t.Fatalf("rule-x must appear under Newly recorded, got:\n%s", got)
		}
		if strings.Index(got, "rule-f1") > strings.Index(got, "No longer reported (1):") {
			t.Fatalf("rule-f1 must appear under Fixed by recent edits, got:\n%s", got)
		}
		if strings.Index(got, "rule-f2") < strings.Index(got, "No longer reported (1):") {
			t.Fatalf("rule-f2 must appear under No longer reported, got:\n%s", got)
		}
	})
}
