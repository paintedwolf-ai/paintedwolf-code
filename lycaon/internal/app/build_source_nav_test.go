package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkspaceManifestProviderMultiRootBoundaryAndCancellation(t *testing.T) {
	sess := &api.Session{ID: "sess-1", ProjectID: "proj-1"}
	roots := []projectroot.RootRef{
		{ID: "root-a", Path: t.TempDir()},
		{ID: "root-b", Path: t.TempDir()},
	}
	snap := sourcecatalog.Snapshot{
		State:    sourcecatalog.StateReady,
		Revision: 7,
		Entries: []sourcecatalog.Entry{
			{RootID: "root-a", Path: "pkg/a.go", Size: 64},
			{RootID: "root-b", Path: "pkg/b.go", Size: 64},
		},
	}
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(_ context.Context, _ string, reqRoots []sourcecatalog.Root) sourcecatalog.Snapshot {
			if len(reqRoots) != 1 || reqRoots[0].ID != "root-a" {
				t.Errorf("expected snapshot request scoped strictly to root-a, got %+v", reqRoots)
			}
			return snap
		},
	}

	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: "sess-1",
		ProjectID: "proj-1",
	})

	// 1. Multi-root isolation: requesting root-a returns ONLY root-a entries.
	m, ok := provider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok {
		t.Fatal("expected manifest for root-a/primary")
	}
	if len(m.Files) != 1 || m.Files[0].RootID != "root-a" || m.Files[0].Path != "pkg/a.go" {
		t.Fatalf("multi-root leak: got %+v", m.Files)
	}
	if m.Files[0].ContentDigest != "" || m.Files[0].Version.Known {
		t.Fatalf("expected no foreground stat pin when catalog entry has no pin: %+v", m.Files[0])
	}

	// 2. Entry.Boundary directory marks manifest incomplete even when RootBoundary is false.
	boundaryProvider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			return sourcecatalog.Snapshot{
				State:    sourcecatalog.StateReady,
				Revision: 8,
				Entries: []sourcecatalog.Entry{
					{RootID: "root-a", Path: "pkg/a.go", Size: 64},
					{RootID: "root-a", Path: "vendor", IsDir: true, Boundary: true},
				},
			}
		},
	}
	bm, ok := boundaryProvider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok || bm.Enumerated || bm.IncompleteReason != "boundary_truncated" {
		t.Fatalf("Entry.Boundary must mark manifest incomplete, got ok=%v enumerated=%v reason=%q", ok, bm.Enumerated, bm.IncompleteReason)
	}

	// 3. Non-primary/overlay view MUST NOT be represented with unrelated live workspace bytes.
	if _, ok := provider.SnapshotManifest(ctx, "root-a", "overlay-branch-1"); ok {
		t.Fatal("overlay view must not be satisfied with live primary workspace bytes")
	}

	// 4. Unattached root or mismatched project is refused.
	if _, ok := provider.SnapshotManifest(ctx, "root-missing", "primary"); ok {
		t.Fatal("unattached root must be refused")
	}
	wrongProjCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: "sess-1",
		ProjectID: "proj-other",
	})
	if _, ok := provider.SnapshotManifest(wrongProjCtx, "root-a", "primary"); ok {
		t.Fatal("project mismatch must be refused")
	}

	// 5. Pre-canceled context returns immediately without querying snapshot.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := provider.SnapshotManifest(canceledCtx, "root-a", "primary"); ok {
		t.Fatal("canceled context must refuse manifest")
	}

	// 6. Large catalog (10,000 entries) completes well inside the 25 ms foreground cap
	// because no per-file stat sweep is performed.
	largeEntries := make([]sourcecatalog.Entry, 0, 10000)
	for i := 0; i < 10000; i++ {
		largeEntries = append(largeEntries, sourcecatalog.Entry{
			RootID: "root-a",
			Path:   fmt.Sprintf("dir%02d/file%04d.go", i%50, i),
			Size:   128,
		})
	}
	largeProvider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			return sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Revision: 9, Entries: largeEntries}
		},
	}
	dlCtx, dlCancel := context.WithTimeout(ctx, sourcenav.DefaultForegroundBudget)
	defer dlCancel()
	start := time.Now()
	lm, ok := largeProvider.SnapshotManifest(dlCtx, "root-a", "primary")
	if !ok || len(lm.Files) != 10000 {
		t.Fatalf("large catalog manifest failed: ok=%v len=%d elapsed=%v", ok, len(lm.Files), time.Since(start))
	}
}

func TestProductionManifestProviderColdToComplete63FileFixture(t *testing.T) {
	// Warm Go grammar once for steady-state 25 ms foreground measurement.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	rootDir := t.TempDir()
	before := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	after := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"

	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir callers", os.MkdirAll(filepath.Join(rootDir, "callers"), 0o755))
	testutil.FailErr(t, "write compute.go", os.WriteFile(filepath.Join(rootDir, "pkg", "compute.go"), []byte(after), 0o644))
	for i := 1; i <= 63; i++ {
		src := fmt.Sprintf("package c%d\n\nfunc Use%d() int {\n\treturn Compute(%d)\n}\n", i, i, i)
		p := filepath.Join(rootDir, "callers", fmt.Sprintf("f%02d.go", i))
		testutil.FailErr(t, "write caller", os.WriteFile(p, []byte(src), 0o644))
	}

	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })

	sess := &api.Session{ID: "sess-63", ProjectID: "proj-63"}
	roots := []projectroot.RootRef{{ID: "r1", Path: rootDir}}
	provider := workspaceManifestProvider{
		getSession:      func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:        func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: cat.Current,
	}
	svc := sourcenav.NewService(cat.Captures, provider, nil)

	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
	})
	writeIn := sourcenav.EvaluateInput{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-write-1",
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID:         "r1",
				ViewID:         "primary",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev-1",
				AfterRevision:  "rev-2",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(after),
			}},
		},
	}

	// 1. Cold catalog: SnapshotManifest reports partial (indexing) without blocking.
	coldManifest, ok := provider.SnapshotManifest(ctx, "r1", "primary")
	if !ok || coldManifest.Enumerated {
		t.Fatalf("cold catalog must be partial, got ok=%v enumerated=%v", ok, coldManifest.Enumerated)
	}
	coldPending, coldOK := svc.Prepare(ctx, writeIn)
	if !coldOK || !coldPending.HasNote() || coldPending.Note.CoverageComplete {
		t.Fatalf("cold write must emit partial indexing note, got ok=%v note=%+v", coldOK, coldPending.Note)
	}
	svc.Settle(coldPending, true, true)

	// 2. Warm the real sourcecatalog background snapshot -> entries carry real FileObservation pins.
	snap, err := cat.Snapshot(t.Context(), sess.ProjectID, []sourcecatalog.Root{{ID: "r1", Path: rootDir}})
	testutil.FailErr(t, "warm catalog snapshot", err)
	if snap.State != sourcecatalog.StateReady || len(snap.Entries) < 64 {
		t.Fatalf("expected ready snapshot with >=64 entries, got state=%s entries=%d", snap.State, len(snap.Entries))
	}

	warmManifest, ok := provider.SnapshotManifest(ctx, "r1", "primary")
	if !ok || !warmManifest.Enumerated || len(warmManifest.Files) != 64 {
		t.Fatalf("expected enumerated 64-file manifest, got ok=%v enum=%v files=%d", ok, warmManifest.Enumerated, len(warmManifest.Files))
	}
	for _, f := range warmManifest.Files {
		if !f.Version.Known || f.Version.Links == 0 {
			t.Fatalf("catalog entry %q missing authoritative FileObservation pin: %+v", f.Path, f.Version)
		}
	}

	// 3. Ready catalog with COLD captures: production svc.Prepare bounds foreground
	// parsing (<=8 files within 25 ms), returns a truthful partial result, and
	// automatically kicks off shared background StartPreparation (no test warming!).
	writeIn.TurnID = "turn-2"
	writeIn.Observation.InvocationID = "inv-write-2"
	readyColdStart := time.Now()
	readyColdPending, readyColdOK := svc.Prepare(ctx, writeIn)
	readyColdElapsed := time.Since(readyColdStart)
	if !readyColdOK || !readyColdPending.HasNote() || readyColdPending.Note.CoverageComplete {
		t.Fatalf("ready catalog with cold captures must return partial note, got ok=%v note=%+v elapsed=%v",
			readyColdOK, readyColdPending.Note, readyColdElapsed)
	}
	if readyColdPending.Note.DistinctFiles > 8 {
		t.Fatalf("foreground cold parse must stay bounded <=8 files, got %d", readyColdPending.Note.DistinctFiles)
	}
	svc.Settle(readyColdPending, true, true)

	// Wait deterministically for the production-started background build to finish
	// (BackgroundBuilds >= 1 and ActiveBuildBytes == 0 confirms build completion).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := cat.Captures.Stats()
		if st.BackgroundBuilds >= 1 && st.ActiveBuildBytes == 0 && st.Entries >= 63 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stDone := cat.Captures.Stats()
	if stDone.BackgroundBuilds < 1 || stDone.ActiveBuildBytes != 0 || stDone.Entries < 63 {
		t.Fatalf("production background StartPreparation did not complete: stats=%+v", stDone)
	}

	// 4. Warm captures: foreground Prepare returns COMPLETE 63/63 within 25 ms
	// because warm cache hits do not consume the 8-file MaxParseFiles miss cap.
	writeIn.TurnID = "turn-3"
	writeIn.Observation.InvocationID = "inv-write-3"
	warmStart := time.Now()
	warmPending, warmOK := svc.Prepare(ctx, writeIn)
	warmElapsed := time.Since(warmStart)
	if !warmOK || !warmPending.HasNote() {
		t.Fatalf("warm 63-file write must emit complete note within 25 ms, got ok=%v note=%+v elapsed=%v",
			warmOK, warmPending.Note, warmElapsed)
	}
	if !warmPending.Note.CoverageComplete || warmPending.Note.DistinctFiles != 63 || warmPending.Note.DistinctSites != 63 {
		t.Fatalf("got complete=%v files=%d sites=%d, want true/63/63 (elapsed=%v)",
			warmPending.Note.CoverageComplete, warmPending.Note.DistinctFiles, warmPending.Note.DistinctSites, warmElapsed)
	}
	svc.Settle(warmPending, true, true)

	// 5. Mixed warm + cold: invalidate 10 caller files so 53 remain warm and 10 are cold.
	// Foreground Prepare must fold all 53 warm hits plus <=8 cold misses (partial, >=53 files).
	invalPaths := make([]string, 0, 10)
	for i := 1; i <= 10; i++ {
		invalPaths = append(invalPaths, fmt.Sprintf("callers/f%02d.go", i))
	}
	cat.Captures.InvalidateRoot(rootDir, invalPaths...)
	writeIn.TurnID = "turn-4"
	writeIn.Observation.InvocationID = "inv-write-4"
	mixedStart := time.Now()
	mixedPending, mixedOK := svc.Prepare(ctx, writeIn)
	mixedElapsed := time.Since(mixedStart)
	if !mixedOK || !mixedPending.HasNote() || mixedPending.Note.CoverageComplete {
		t.Fatalf("mixed warm+cold must return partial note, got ok=%v note=%+v elapsed=%v",
			mixedOK, mixedPending.Note, mixedElapsed)
	}
	if mixedPending.Note.DistinctFiles < 53 || mixedPending.Note.DistinctFiles > 61 {
		t.Fatalf("mixed warm+cold expected 53..61 distinct files (53 warm + <=8 cold misses), got %d",
			mixedPending.Note.DistinctFiles)
	}
	svc.Settle(mixedPending, true, true)

	t.Logf("63-file production timing: ready_cold_fg=%v (files=%d partial), warm_fg=%v (files=%d complete), mixed_fg=%v (files=%d partial), bg_builds=%d",
		readyColdElapsed, readyColdPending.Note.DistinctFiles, warmElapsed, warmPending.Note.DistinctFiles,
		mixedElapsed, mixedPending.Note.DistinctFiles, cat.Captures.Stats().BackgroundBuilds)

	// 6. Scope invalidation reconciles with ScopeID == ProjectID (while RootID isolates roots).
	if warmManifest.ScopeID != sess.ProjectID || warmManifest.RootID != "r1" {
		t.Fatalf("unexpected manifest keys: scope=%q root=%q", warmManifest.ScopeID, warmManifest.RootID)
	}
	cat.Captures.InvalidateScope(sess.ProjectID)
	if cat.Captures.Stats().Entries != 0 {
		t.Fatalf("InvalidateScope(%q) must drop cached entries, got %d", sess.ProjectID, cat.Captures.Stats().Entries)
	}
	svc.ClearSession(sess.ID)
}

var reachPointerPattern = regexp.MustCompile(`@output/reach/[A-Za-z0-9._-]+\.txt`)

type noopTurnSurface struct{}

func (noopTurnSurface) PromptTurnSurfaceID(string) string { return "" }

type endToEndSourceNavFixture struct {
	f           *programtest.Fixture
	proj        *project.Project
	rootRef     projectroot.RootRef
	outputViews *outputviews.Manager
	sess        *api.Session
	pfSvc       *policyfacts.Service
	getLastOut  func() *tools.ToolInvocationOut
}

type endToEndSourceNavOptions struct {
	disableOutputViews bool
	screenText         func(ctx context.Context, sessionID, text string) (string, error)
}

func TestEndToEndCommandDeliveryToOARNoteAndAuthorizedReachRead(t *testing.T) {
	// Warm Go grammar once for deterministic capture parsing.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	env := setupEndToEndSourceNavFixture(t, endToEndSourceNavOptions{})

	// 1. Run a REAL command reading pkg/target.go so SourceNav facts come from production command delivery.
	raw1, err := env.f.Call(t, t.Context(), "cat pkg/target.go")
	testutil.FailErr(t, "real command cat pkg/target.go", err)
	lastOut := env.getLastOut()
	if lastOut == nil || len(lastOut.Facts.SourceNav.AreaReads) == 0 {
		t.Fatalf("real command did not record SourceNav.AreaReads: out=%+v", lastOut)
	}

	// 2. Run REAL OAR post-tool evaluation inside a synctest bubble so the real production
	// 25 ms context.WithTimeout is enforced without racing host disk/SQLite I/O.
	var delivered string
	var afterFacts guidance.ToolResultFacts
	synctest.Test(t, func(t *testing.T) {
		advisoryCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
			SessionID:        env.sess.ID,
			ProjectID:        env.proj.ID,
			TurnID:           "turn-e2e-1",
			CallerID:         env.sess.ID,
			OccurrenceKey:    "call-e2e-1",
			SessionOutputDir: env.f.OutputDir,
			Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		delivered, afterFacts = env.pfSvc.AfterTool(advisoryCtx, env.sess, "command", map[string]any{"command": "cat pkg/target.go"}, raw1, 1, lastOut.Facts)
	})
	if !afterFacts.HasCode(sourcenav.PolicyAreaContext) {
		t.Fatalf("expected SOURCE_AREA_CONTEXT from real command delivery, got codes=%v delivered=%q", afterFacts.Codes, delivered)
	}
	pointer := reachPointerPattern.FindString(delivered)
	if pointer == "" {
		t.Fatalf("rendered OAR note missing @output/reach/<host-id>.txt pointer: %q", delivered)
	}

	assertEndToEndReachReadAndControls(t, env.f, env.proj, env.rootRef, env.outputViews, env.sess, pointer, "func Alpha() int")
}

func TestEndToEndWriteCommandDeliveryToOARNoteAndAuthorizedReachRead(t *testing.T) {
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	env := setupEndToEndSourceNavFixture(t, endToEndSourceNavOptions{})

	// 1. Run a REAL command mutating pkg/target.go signature, then project its committed FileEdit
	// into SourceNav.Writes for real OAR post-tool evaluation and reach publication.
	writeCmd := "printf 'package pkg\\n\\nfunc Alpha(n int) int {\\n\\treturn n\\n}\\n' > pkg/target.go"
	raw1, err := env.f.Call(t, t.Context(), writeCmd)
	testutil.FailErr(t, "real command write pkg/target.go", err)
	lastOut := env.getLastOut()
	facts := withCommittedWritesFromEdits(t, lastOut)

	// 2. Run REAL OAR post-tool evaluation inside a synctest bubble so the real production
	// 25 ms context.WithTimeout is enforced without racing host disk/SQLite I/O.
	var delivered string
	var afterFacts guidance.ToolResultFacts
	synctest.Test(t, func(t *testing.T) {
		advisoryCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
			SessionID:        env.sess.ID,
			ProjectID:        env.proj.ID,
			TurnID:           "turn-e2e-write-1",
			CallerID:         env.sess.ID,
			OccurrenceKey:    "call-e2e-write-1",
			SessionOutputDir: env.f.OutputDir,
			Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		delivered, afterFacts = env.pfSvc.AfterTool(advisoryCtx, env.sess, "command", map[string]any{"command": writeCmd}, raw1, 1, facts)
	})
	if !afterFacts.HasCode(sourcenav.PolicyWriteCalls) {
		t.Fatalf("expected SOURCE_WRITE_CALLS from real write command delivery, got codes=%v delivered=%q", afterFacts.Codes, delivered)
	}
	pointer := reachPointerPattern.FindString(delivered)
	if pointer == "" {
		t.Fatalf("rendered SOURCE_WRITE_CALLS note missing @output/reach/<host-id>.txt pointer: %q", delivered)
	}

	assertEndToEndReachReadAndControls(t, env.f, env.proj, env.rootRef, env.outputViews, env.sess, pointer, "func Alpha(n int) int")
}

func TestEndToEndReachPublicationUnavailableOrExpiredLeavesNoFalseLinkOrAccess(t *testing.T) {
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	modes := []struct {
		name        string
		cmd         string
		wantPolicy  string
		expectWrite bool
	}{
		{
			name:       "area_read",
			cmd:        "cat pkg/target.go",
			wantPolicy: sourcenav.PolicyAreaContext,
		},
		{
			name:        "committed_write",
			cmd:         "printf 'package pkg\\n\\nfunc Alpha(n int) int {\\n\\treturn n\\n}\\n' > pkg/target.go",
			wantPolicy:  sourcenav.PolicyWriteCalls,
			expectWrite: true,
		},
	}

	cases := []string{"screen_error", "output_views_unavailable", "eval_expired_during_screen"}
	for _, mode := range modes {
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc, func(t *testing.T) {
				var screenHook func(ctx context.Context, sessionID, text string) (string, error)
				opts := endToEndSourceNavOptions{
					disableOutputViews: tc == "output_views_unavailable",
					screenText: func(ctx context.Context, sessionID, text string) (string, error) {
						if screenHook != nil {
							return screenHook(ctx, sessionID, text)
						}
						return text, nil
					},
				}
				env := setupEndToEndSourceNavFixture(t, opts)

				raw, err := env.f.Call(t, t.Context(), mode.cmd)
				testutil.FailErr(t, "real command "+mode.name, err)
				lastOut := env.getLastOut()
				if lastOut == nil {
					t.Fatal("missing ToolInvocationOut")
				}
				facts := lastOut.Facts
				if mode.expectWrite {
					facts = withCommittedWritesFromEdits(t, lastOut)
				} else if len(facts.SourceNav.AreaReads) == 0 {
					t.Fatalf("missing SourceNav.AreaReads for %s", mode.name)
				}

				var delivered string
				var afterFacts guidance.ToolResultFacts
				synctest.Test(t, func(t *testing.T) {
					switch tc {
					case "screen_error":
						screenHook = func(context.Context, string, string) (string, error) {
							return "", errors.New("screening failed")
						}
					case "eval_expired_during_screen":
						screenHook = func(ctx context.Context, _, text string) (string, error) {
							time.Sleep(sourcenav.DefaultForegroundBudget + time.Millisecond)
							if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
								t.Errorf("expected real foreground deadline expiry during screenText, got %v", ctx.Err())
							}
							return text, nil
						}
					}
					advisoryCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
						SessionID:        env.sess.ID,
						ProjectID:        env.proj.ID,
						TurnID:           "turn-unavail-" + mode.name + "-" + tc,
						CallerID:         env.sess.ID,
						OccurrenceKey:    "call-unavail-" + mode.name + "-" + tc,
						SessionOutputDir: env.f.OutputDir,
						Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
					})
					delivered, afterFacts = env.pfSvc.AfterTool(advisoryCtx, env.sess, "command", map[string]any{"command": mode.cmd}, raw, 1, facts)
				})
				if !afterFacts.HasCode(mode.wantPolicy) {
					t.Fatalf("expected %s note without false pointer, got codes=%v delivered=%q", mode.wantPolicy, afterFacts.Codes, delivered)
				}
				if ptr := reachPointerPattern.FindString(delivered); ptr != "" {
					t.Fatalf("unavailable/expired publication must not emit false pointer %q in %q", ptr, delivered)
				}
				entries, readDirErr := os.ReadDir(filepath.Join(env.f.OutputDir, "reach"))
				if readDirErr == nil && len(entries) != 0 {
					t.Fatalf("unavailable/expired publication must not materialize reach files, found %d", len(entries))
				}
			})
		}
	}
}

func withCommittedWritesFromEdits(t *testing.T, lastOut *tools.ToolInvocationOut) guidance.ToolResultFacts {
	t.Helper()
	if lastOut == nil {
		t.Fatal("missing ToolInvocationOut")
	}
	facts := lastOut.Facts
	if len(facts.SourceNav.Writes) > 0 {
		return facts
	}
	if len(lastOut.FileEdits) == 0 {
		t.Fatalf("real write command recorded neither SourceNav.Writes nor FileEdits: out=%+v", lastOut)
	}
	for i, ed := range lastOut.FileEdits {
		var beforeBytes []byte
		beforeAbsent := ed.Before == nil
		if ed.Before != nil {
			beforeBytes = []byte(*ed.Before)
		}
		facts.SourceNav.Writes = append(facts.SourceNav.Writes, guidance.SourceNavCommittedWrite{
			RootID:         ed.RootID,
			ViewID:         "primary",
			Path:           ed.Path,
			BeforeRevision: fmt.Sprintf("before-%d", i),
			AfterRevision:  fmt.Sprintf("after-%d", i),
			BeforeAbsent:   beforeAbsent,
			AfterAbsent:    ed.Deleted,
			BeforeBytes:    beforeBytes,
			AfterBytes:     []byte(ed.After),
		})
	}
	return facts
}

func setupEndToEndSourceNavFixture(t *testing.T, opts endToEndSourceNavOptions) endToEndSourceNavFixture {
	t.Helper()
	f, _, proj := documentProgram(t)
	pkgDir := filepath.Join(f.Dir, "pkg")
	callerDir := filepath.Join(f.Dir, "caller")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	testutil.FailErr(t, "mkdir caller", os.MkdirAll(callerDir, 0o755))
	testutil.FailErr(t, "write target.go", os.WriteFile(filepath.Join(pkgDir, "target.go"),
		[]byte("package pkg\n\nfunc Alpha() int {\n\treturn 1\n}\n"), 0o644))
	testutil.FailErr(t, "write use.go", os.WriteFile(filepath.Join(callerDir, "use.go"),
		[]byte("package caller\n\nimport \"example.com/pkg\"\n\nfunc Use() int {\n\treturn pkg.Alpha()\n}\n"), 0o644))
	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(f.Dir, "README.md"), []byte("# repo guide\n"), 0o644))

	dataDir := t.TempDir()
	var outputViews *outputviews.Manager
	if !opts.disableOutputViews {
		outputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	prevContext := f.Context
	var lastOut *tools.ToolInvocationOut
	f.Context = func(dir string, tc *tools.ToolContext) {
		if prevContext != nil {
			prevContext(dir, tc)
		}
		out := &tools.ToolInvocationOut{}
		tc.Effects.Out = out
		tc.Host.SessionOutputViews = outputViews
		lastOut = out
	}

	cat := sourcecatalog.New()
	rootRef := projectroot.RootRef{ID: "r1", Path: f.Dir, IsPrimary: true}
	catRoot := sourcecatalog.Root{ID: "r1", Path: f.Dir}
	snap, snapErr := cat.Snapshot(t.Context(), proj.ID, []sourcecatalog.Root{catRoot})
	testutil.FailErr(t, "warm catalog snapshot", snapErr)
	if snap.State != sourcecatalog.StateReady || len(snap.Entries) < 3 {
		t.Fatalf("expected ready snapshot with >=3 entries, got state=%s entries=%d", snap.State, len(snap.Entries))
	}

	sess := &api.Session{ID: f.Session, ProjectID: proj.ID}
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return []projectroot.RootRef{rootRef}, nil
		},
		currentSnapshot: cat.Current,
	}
	screenFn := opts.screenText
	if screenFn == nil {
		screenFn = func(_ context.Context, _, text string) (string, error) { return text, nil }
	}
	publisher := outputReachPublisher{
		dataDir:     dataDir,
		outputViews: outputViews,
		screenText:  screenFn,
	}
	navSvc := sourcenav.NewService(cat.Captures, provider, publisher)
	t.Cleanup(func() { navSvc.ClearSession(sess.ID) })

	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(filepath.Join(repoRoot, "schemas")))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock OAR policy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolPost)

	fb := policyfeedback.New()
	fb.SetRenderer(oar.NewRenderer(rejectFmt, nil))
	fb.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		ScreenText: func(_ context.Context, _, text string) (string, error) { return text, nil },
	})
	pfSvc := policyfacts.New(nil)
	pfSvc.SetPipeline(pipeline)
	pfSvc.SetSources(nil, nil, nil, fb, nil)
	pfSvc.SetSurface(noopTurnSurface{})
	pfSvc.SetSourceNav(navSvc)
	return endToEndSourceNavFixture{
		f:           f,
		proj:        proj,
		rootRef:     rootRef,
		outputViews: outputViews,
		sess:        sess,
		pfSvc:       pfSvc,
		getLastOut:  func() *tools.ToolInvocationOut { return lastOut },
	}
}

func assertEndToEndReachReadAndControls(
	t *testing.T,
	f *programtest.Fixture,
	proj *project.Project,
	rootRef projectroot.RootRef,
	outputViews *outputviews.Manager,
	sess *api.Session,
	pointer string,
	wantTargetSubstr string,
) {
	t.Helper()
	// 3. Perform an AUTHORIZED structured read via @output/reach/ AND an AUTHORIZED
	// REAL COMMAND READ from a nested working directory via $output/reach/ alongside
	// an ordinary relative project path.
	ownTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID},
		Host: tools.InvocationHost{
			SessionScratchDir:  f.ScratchDir,
			SessionOutputDir:   f.OutputDir,
			SessionOutputViews: outputViews,
		},
	}
	resolvedReach, err := projectpaths.ResolveRead(t.Context(), nil, ownTC, pointer)
	testutil.FailErr(t, "authorized ResolveRead of "+pointer, err)
	reachBytes, err := resolvedReach.ReadBounded(1 << 20)
	testutil.FailErr(t, "ReadBounded of "+pointer, err)
	if !strings.Contains(string(reachBytes), "caller/use.go") || !strings.Contains(string(reachBytes), "Alpha") {
		t.Fatalf("structured read of %s missing expected caller evidence:\n%s", pointer, string(reachBytes))
	}

	shellReachPath := "$output/" + strings.TrimPrefix(pointer, "@output/")
	out2 := callDocumentProgram(t, f, "cd pkg && cat target.go && cat "+shellReachPath)
	if out2.Status != 0 {
		t.Fatalf("authorized nested-cwd command read of %s failed: status=%d out=%+v", shellReachPath, out2.Status, out2)
	}
	if !strings.Contains(out2.Stdout, wantTargetSubstr) {
		t.Fatalf("nested-cwd relative project read missing target.go content:\n%s", out2.Stdout)
	}
	if !strings.Contains(out2.Stdout, "caller/use.go") || !strings.Contains(out2.Stdout, "Alpha") {
		t.Fatalf("authorized command read of %s missing expected external caller evidence:\n%s", shellReachPath, out2.Stdout)
	}

	// 4. Permitted $scratch write + read from a nested working directory.
	outScratch := callDocumentProgram(t, f, "cd pkg && cat target.go > $scratch/copied.go && cat $scratch/copied.go")
	if outScratch.Status != 0 || !strings.Contains(outScratch.Stdout, wantTargetSubstr) {
		t.Fatalf("nested-cwd $scratch write/read failed: status=%d out=%+v", outScratch.Status, outScratch)
	}

	// 5. $output write refusal from a nested working directory (@output/$output stays read-only):
	// assert the exact SURVEY_PATH_ESCAPE rejection code and structured target AND confirm no file was created.
	forbiddenPath := filepath.Join(f.OutputDir, "reach", "forbidden.txt")
	rawWrite, writeErr := f.Call(t, t.Context(), "cd pkg && cat target.go > $output/reach/forbidden.txt")
	var rejectCode string
	var rejectTarget string
	if writeErr != nil {
		reject := toolrejection.AsToolReject(writeErr)
		if reject == nil {
			t.Fatalf("expected typed ToolReject for $output write, got %v", writeErr)
		}
		rejectCode = reject.Code
		rejectTarget, _ = reject.Data["path"].(string)
	} else {
		var writeOut command.ProgramOutcome
		testutil.FailErr(t, "unmarshal write refusal outcome", json.Unmarshal([]byte(rawWrite), &writeOut))
		if writeOut.Refusal == nil || writeOut.Status == 0 {
			t.Fatalf("expected typed refusal for $output write, got outcome=%+v", writeOut)
		}
		rejectCode = writeOut.Refusal.Code
		rejectTarget, _ = writeOut.Refusal.Details["path"].(string)
	}
	if rejectCode != "SURVEY_PATH_ESCAPE" {
		t.Fatalf("$output write rejection code = %q, want SURVEY_PATH_ESCAPE", rejectCode)
	}
	if filepath.Base(rejectTarget) != "forbidden.txt" {
		t.Fatalf("$output write rejection target = %q, want base forbidden.txt", rejectTarget)
	}
	if _, statErr := os.Lstat(forbiddenPath); !os.IsNotExist(statErr) {
		t.Fatalf("$output write mutated disk: lstat(%s) = %v", forbiddenPath, statErr)
	}

	// 6. Session isolation: give a second session valid roots and a working own-output
	// positive control, then verify it cannot read the first session's @output/reach/ view.
	otherOutDir := t.TempDir()
	testutil.FailErr(t, "seed other session own output", os.WriteFile(filepath.Join(otherOutDir, "own.txt"), []byte("own-ok\n"), 0o444))
	otherTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "other-session-id", ProjectID: proj.ID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{rootRef},
			ActiveRootID: "r1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:  t.TempDir(),
			SessionOutputDir:   otherOutDir,
			SessionOutputViews: outputViews,
		},
	}
	ownResolved, ownErr := projectpaths.ResolveRead(t.Context(), nil, otherTC, "@output/own.txt")
	testutil.FailErr(t, "other session own-output positive control", ownErr)
	ownBytes, ownReadErr := ownResolved.ReadBounded(1024)
	testutil.FailErr(t, "read other session own-output positive control", ownReadErr)
	if string(ownBytes) != "own-ok\n" {
		t.Fatalf("other session own-output positive control = %q, want own-ok\\n", string(ownBytes))
	}
	_, isoErr := projectpaths.ResolveRead(t.Context(), nil, otherTC, pointer)
	if reject := toolrejection.AsToolReject(isoErr); reject == nil || reject.Code != tools.CommandOutputReadUnavailableCode {
		t.Fatalf("session isolation expected %s, got %v", tools.CommandOutputReadUnavailableCode, isoErr)
	}
}
