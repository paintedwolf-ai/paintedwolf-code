package worker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreviewForSessionWritesSpillPathOnConflict(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-spill")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "d.go"), []byte("branch\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "d.go"), []byte("primary-changed\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-spill",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"d.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"d.go": {Content: "original\n"}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	dataDir := t.TempDir()
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject:  mergeRejectFmt(t),
		DataDir: dataDir,
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-spill", "hunks", []string{"d.go"})
	testutil.FailErr(t, "PreviewForSession", err)
	if !strings.HasPrefix(out.SpillPath, "promote-spills/job-spill-") || !strings.HasSuffix(out.SpillPath, ".json") {
		t.Fatalf("spill_path=%q want promote-spills/job-spill-<nonce>.json", out.SpillPath)
	}
	data, err := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(dataDir, testdbseed.DefaultProjectID), out.SpillPath))
	testutil.FailErr(t, "read spill", err)
	var spill api.WorkerMergeResult
	testutil.FailErr(t, "unmarshal spill", json.Unmarshal(data, &spill))
	if len(spill.Conflicts) != 1 || spill.Conflicts[0].Primary == "" || spill.Conflicts[0].Branch == "" {
		t.Fatalf("spill conflicts=%+v", spill.Conflicts)
	}
}

func TestPreviewForSessionPathFilter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-path")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "a.go"), []byte("branch-a\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "b.go"), []byte("branch-b\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "a.go"), []byte("primary-a\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "b.go"), []byte("same-b\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-path",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go", "b.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"a.go": {Content: "original-a\n"}, "b.go": {Content: "same-b\n"}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject: mergeRejectFmt(t),
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-path", "hunks", []string{"a.go"})
	testutil.FailErr(t, "PreviewForSession path", err)
	if len(out.Paths) != 1 || out.Paths[0] != "a.go" {
		t.Fatalf("paths=%v", out.Paths)
	}
	if len(out.Conflicts) != 1 || out.Conflicts[0].Path != "a.go" {
		t.Fatalf("conflicts=%v", out.Conflicts)
	}
}

func TestPreviewForSessionRejectsUnchangedPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-oos")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	task := &api.WorkerTask{
		ID:                    "job-oos",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"in.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"in.go": {Content: "x\n"}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject: mergeRejectFmt(t),
	}
	_, err := svc.PreviewForSession(ctx, "parent-1", "job-oos", "hunks", []string{"other.go"})
	if err == nil || !strings.Contains(err.Error(), policycode.OverlayPromoteNoPaths.String()) {
		t.Fatalf("expected no changed paths: %v", err)
	}
}

const maxPromoteRejectRenderedBytes = 4096

func appendChangedEntry(out *api.WorkerMergeResult, p string, kind workercompletion.ChangedEntryKind) {
	out.AddChangedEntry(p, string(kind), false)
}

func makeSyntheticMergeResult(mode string, status api.WorkerMergeStatus, cleanCount, conflictCount, droppedCount int, pathLen int, resolutionPayloadBytes int, hostDataDir, jobID string) api.WorkerMergeResult {
	total := cleanCount + conflictCount + droppedCount
	out := api.WorkerMergeResult{
		JobID:          jobID,
		ResultHandle:   "result-" + jobID,
		Mode:           mode,
		Status:         status,
		SpillHostDir:   hostDataDir,
		SuggestedPaths: []string{"src/**"},
		Paths:          make([]string, 0, total),
		PathStatus:     make([]api.WorkerPromotePathStatus, 0, total),
	}
	pad := ""
	if pathLen > 32 {
		pad = strings.Repeat("x", pathLen-32) + "/"
	}
	for i := 0; i < cleanCount; i++ {
		folder := ".build"
		if i%10 == 0 {
			folder = "src/pkg"
		}
		p := fmt.Sprintf("%s/%sf%06d.go", folder, pad, i)
		out.Paths = append(out.Paths, p)
		outcome := api.WorkerPromotePathOutcomeClean
		if mode == "merge" && status == api.WorkerMergeStatusMerged {
			outcome = api.WorkerPromotePathOutcomeApplied
			out.Applied = append(out.Applied, p)
		} else {
			out.CleanPaths = append(out.CleanPaths, p)
		}
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: outcome})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
		out.ReadyResolutions = append(out.ReadyResolutions, api.WorkerReadyResolution{
			Path:      p,
			Status:    outcome,
			PathClass: "text",
			Action:    api.WorkerPromoteResolutionActionKeepBoth,
		})
	}
	for i := 0; i < droppedCount; i++ {
		p := fmt.Sprintf(".cache/%sd%06d.tmp", pad, i)
		out.Paths = append(out.Paths, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{
			Path:   p,
			Status: api.WorkerPromotePathOutcome("dropped"),
		})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
	}
	for i := 0; i < conflictCount; i++ {
		p := fmt.Sprintf("src/conflict/%sc%04d.go", pad, i)
		out.Paths = append(out.Paths, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{
			Path:         p,
			Status:       api.WorkerPromotePathOutcomeConflict,
			HunkCount:    2,
			ConflictTier: api.WorkerPromoteConflictTierOverlappingEdit,
		})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
		out.Conflicts = append(out.Conflicts, api.WorkerMergeConflict{
			Path:         p,
			Reason:       api.WorkerPromoteReasonThreeWayUnresolved,
			ConflictTier: api.WorkerPromoteConflictTierOverlappingEdit,
		})
		out.ConflictDigest = append(out.ConflictDigest, api.WorkerPromoteConflictDigest{
			Path:         p,
			ConflictTier: api.WorkerPromoteConflictTierOverlappingEdit,
			Summary:      []string{"L1-3: primary vs branch"},
		})
		payload := ""
		if resolutionPayloadBytes > 0 {
			payload = strings.Repeat("a", resolutionPayloadBytes)
		}
		out.ReadyResolutions = append(out.ReadyResolutions, api.WorkerReadyResolution{
			Path:            p,
			Status:          api.WorkerPromotePathOutcomeConflict,
			PathClass:       "text",
			ConflictTier:    api.WorkerPromoteConflictTierOverlappingEdit,
			Action:          api.WorkerPromoteResolutionActionKeepBoth,
			ProposedContent: payload,
			NeedsReview:     payload == "",
		})
	}
	return out
}

func assertOverlayResultInvariants(t *testing.T, out api.WorkerMergeResult, proj worker.OverlayToolResult) []byte {
	t.Helper()
	raw, err := json.Marshal(proj)
	testutil.FailErr(t, "marshal OverlayToolResult", err)

	// I1: byte ceiling.
	if len(raw) > worker.MaxOverlayResultBytes {
		t.Fatalf("I1 violated: len=%d > MaxOverlayResultBytes=%d", len(raw), worker.MaxOverlayResultBytes)
	}

	// Removed arrays must never appear on the wire.
	var wire map[string]any
	testutil.FailErr(t, "unmarshal wire map", json.Unmarshal(raw, &wire))
	for _, forbidden := range []string{"paths", "changed_paths", "clean_paths", "applied", "path_status"} {
		if _, exists := wire[forbidden]; exists {
			t.Fatalf("forbidden legacy field %q present in tool output", forbidden)
		}
	}

	// I3: status_counts sum equals covered entries, and
	// file_status_counts + dir_status_counts == status_counts per outcome.
	sumCounts := 0
	for outcome, c := range proj.StatusCounts {
		sumCounts += c
		if got := proj.FileStatusCounts[outcome] + proj.DirStatusCounts[outcome]; got != c {
			t.Fatalf("I3 violated for outcome %q: file_status_counts(%d)+dir_status_counts(%d)=%d != status_counts(%d)",
				outcome, proj.FileStatusCounts[outcome], proj.DirStatusCounts[outcome], got, c)
		}
	}
	if sumCounts != len(out.PathStatus) {
		t.Fatalf("I3 violated: sum(status_counts)=%d want %d", sumCounts, len(out.PathStatus))
	}

	// I3: not_clean + not_clean_omitted equals non-clean/non-applied/non-dropped entries.
	wantNotClean := 0
	for _, s := range out.PathStatus {
		if s.Status != api.WorkerPromotePathOutcomeClean &&
			s.Status != api.WorkerPromotePathOutcomeApplied &&
			s.Status != api.WorkerPromotePathOutcome("dropped") {
			wantNotClean++
		}
	}
	if len(proj.NotClean)+proj.NotCleanOmitted != wantNotClean {
		t.Fatalf("I3 violated: not_clean(%d)+omitted(%d) != %d", len(proj.NotClean), proj.NotCleanOmitted, wantNotClean)
	}
	for _, nc := range proj.NotClean {
		if nc.Status == api.WorkerPromotePathOutcomeClean ||
			nc.Status == api.WorkerPromotePathOutcomeApplied ||
			nc.Status == api.WorkerPromotePathOutcome("dropped") {
			t.Fatalf("not_clean contains settled/clean outcome %q for %q", nc.Status, nc.Path)
		}
	}

	// I3: conflict_digest + conflict_digest_omitted.
	if len(proj.ConflictDigest)+proj.ConflictDigestOmitted != len(out.ConflictDigest) {
		t.Fatalf("I3 violated: conflict_digest(%d)+omitted(%d) != %d", len(proj.ConflictDigest), proj.ConflictDigestOmitted, len(out.ConflictDigest))
	}

	// I3: ready_resolutions + ready_resolutions_omitted equals non-clean ready resolutions.
	wantReady := 0
	for _, r := range out.ReadyResolutions {
		if r.Status != api.WorkerPromotePathOutcomeClean &&
			r.Status != api.WorkerPromotePathOutcomeApplied &&
			r.Status != api.WorkerPromotePathOutcome("dropped") {
			wantReady++
		}
	}
	if len(proj.ReadyResolutions)+proj.ReadyResolutionsOmitted != wantReady {
		t.Fatalf("I3 violated: ready_resolutions(%d)+omitted(%d) != %d", len(proj.ReadyResolutions), proj.ReadyResolutionsOmitted, wantReady)
	}

	// I3: source_evidence_refs_omitted accounts for dropped refs.
	if out.SourceEvidence != nil && proj.SourceEvidence != nil {
		if len(proj.SourceEvidence.EvidenceRefs)+proj.SourceEvidenceRefsOmitted != len(out.SourceEvidence.EvidenceRefs) {
			t.Fatalf("I3 violated: source_evidence refs(%d)+omitted(%d) != %d",
				len(proj.SourceEvidence.EvidenceRefs), proj.SourceEvidenceRefsOmitted, len(out.SourceEvidence.EvidenceRefs))
		}
	}

	// I1 + I3: nested changed summary ceiling (4,096 bytes after paths_ref) and exactness.
	if proj.Changed != nil {
		changedRaw, err := json.Marshal(proj.Changed)
		testutil.FailErr(t, "marshal nested changed", err)
		if len(changedRaw) > workercompletion.MaxChangedPathSummaryBytes {
			t.Fatalf("I1 violated on nested changed summary: len=%d > %d", len(changedRaw), workercompletion.MaxChangedPathSummaryBytes)
		}
		groupFiles := proj.Changed.GroupsOmittedFiles
		for _, g := range proj.Changed.Groups {
			groupFiles += g.Files
		}
		if groupFiles != proj.Changed.Files {
			t.Fatalf("I3 violated: group files %d != changed.files %d", groupFiles, proj.Changed.Files)
		}
		if len(proj.Changed.Sample)+proj.Changed.Omitted != proj.Changed.Files+proj.Changed.Directories {
			t.Fatalf("I3 violated: sample(%d)+omitted(%d) != files(%d)+dirs(%d)",
				len(proj.Changed.Sample), proj.Changed.Omitted, proj.Changed.Files, proj.Changed.Directories)
		}
	}
	return raw
}

func mustProjectOverlay(t *testing.T, out api.WorkerMergeResult) worker.OverlayToolResult {
	t.Helper()
	proj, err := worker.ProjectOverlayToolResult(out)
	testutil.FailErr(t, "ProjectOverlayToolResult", err)
	return proj
}

func TestOverlayToolResultPropertyCeilingAndAccounting(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	cases := []struct {
		name      string
		mode      string
		status    api.WorkerMergeStatus
		clean     int
		conflicts int
		dropped   int
		pathLen   int
		resBytes  int
	}{
		{"small_preview", "preview", api.WorkerMergeStatusPending, 8, 0, 0, 24, 0},
		{"small_merge_with_dropped", "merge", api.WorkerMergeStatusMerged, 6, 0, 2, 24, 0},
		{"large_clean_preview", "preview", api.WorkerMergeStatusPending, 3574, 0, 0, 40, 0},
		{"large_clean_merge", "merge", api.WorkerMergeStatusMerged, 3574, 0, 0, 40, 0},
		{"large_3_conflicts", "preview", api.WorkerMergeStatusPending, 3571, 3, 0, 40, 512},
		{"hundred_k_clean", "preview", api.WorkerMergeStatusPending, 100000, 0, 0, 48, 0},
		{"hundred_k_merge", "merge", api.WorkerMergeStatusMerged, 100000, 0, 0, 48, 0},
		{"many_conflicts", "preview", api.WorkerMergeStatusPending, 500, 1000, 0, 64, 128},
		{"long_paths_4096", "preview", api.WorkerMergeStatusPending, 50, 10, 0, 4096, 64},
		{"huge_resolution_4mib", "preview", api.WorkerMergeStatusPending, 100, 2, 0, 32, 4 << 20},
		{"many_handles", "preview", api.WorkerMergeStatusPending, 10, 1, 0, 32, 64},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostDir := t.TempDir()
			out := makeSyntheticMergeResult(tc.mode, tc.status, tc.clean, tc.conflicts, tc.dropped, tc.pathLen, tc.resBytes, hostDir, tc.name)
			if tc.name == "many_handles" {
				for i := 0; i < 60; i++ {
					out.PromoteAfter = append(out.PromoteAfter, fmt.Sprintf("result-after-%02d", i))
					out.BlockedBy = append(out.BlockedBy, fmt.Sprintf("result-block-%02d", i))
					out.OverlapOverlayIDs = append(out.OverlapOverlayIDs, fmt.Sprintf("result-overlap-%02d", i))
				}
			}
			proj := mustProjectOverlay(t, out)
			assertOverlayResultInvariants(t, out, proj)
			if tc.name == "many_handles" {
				if len(proj.PromoteAfter) != worker.MaxOverlayHandleList || proj.PromoteAfterOmitted != 36 {
					t.Fatalf("promote_after=%d omitted=%d", len(proj.PromoteAfter), proj.PromoteAfterOmitted)
				}
				if len(proj.BlockedBy) != worker.MaxOverlayHandleList || proj.BlockedByOmitted != 36 {
					t.Fatalf("blocked_by=%d omitted=%d", len(proj.BlockedBy), proj.BlockedByOmitted)
				}
				if len(proj.OverlapOverlayIDs) != worker.MaxOverlayHandleList || proj.OverlapOverlayIDsOmitted != 36 {
					t.Fatalf("overlap=%d omitted=%d", len(proj.OverlapOverlayIDs), proj.OverlapOverlayIDsOmitted)
				}
			}
		})
	}

	// Randomized property iterations across varied shapes.
	for i := 0; i < 25; i++ {
		clean := 1 + rng.Intn(500)
		conflicts := rng.Intn(40)
		dropped := rng.Intn(10)
		pathLen := 16 + rng.Intn(512)
		resBytes := 0
		if rng.Intn(3) == 0 {
			resBytes = rng.Intn(256 << 10)
		}
		mode := "preview"
		st := api.WorkerMergeStatusPending
		if i%2 == 1 {
			mode = "merge"
			st = api.WorkerMergeStatusMerged
			conflicts = 0
		}
		out := makeSyntheticMergeResult(mode, st, clean, conflicts, dropped, pathLen, resBytes, t.TempDir(), fmt.Sprintf("rand-%d", i))
		proj := mustProjectOverlay(t, out)
		assertOverlayResultInvariants(t, out, proj)
	}
}

func TestConflictsNeverCrowdedOutByCleanPaths(t *testing.T) {
	hostDir := t.TempDir()
	out := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 3574, 3, 0, 32, 256, hostDir, "crowd-check")
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if len(proj.NotClean) != 3 || proj.NotCleanOmitted != 0 {
		t.Fatalf("not_clean=%d omitted=%d want 3, 0", len(proj.NotClean), proj.NotCleanOmitted)
	}
	if len(proj.ConflictDigest) != 3 || proj.ConflictDigestOmitted != 0 {
		t.Fatalf("conflict_digest=%d omitted=%d want 3, 0", len(proj.ConflictDigest), proj.ConflictDigestOmitted)
	}
	if len(proj.ReadyResolutions) != 3 || proj.ReadyResolutionsOmitted != 0 {
		t.Fatalf("ready_resolutions=%d omitted=%d want 3, 0", len(proj.ReadyResolutions), proj.ReadyResolutionsOmitted)
	}
}

func TestOversizedResolutionOmittedWholeAndCounted(t *testing.T) {
	hostDir := t.TempDir()
	out := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 50, 0, 0, 24, 0, hostDir, "oversized-res")
	bigPayload := strings.Repeat("line of proposed file\n", 10000) // ~220 KB
	smallPayload := "package main\nfunc ok() {}\n"
	for _, item := range []struct {
		path    string
		payload string
	}{
		{"src/big.go", bigPayload},
		{"src/small.go", smallPayload},
	} {
		out.Paths = append(out.Paths, item.path)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{
			Path: item.path, Status: api.WorkerPromotePathOutcomeConflict, HunkCount: 1, ConflictTier: api.WorkerPromoteConflictTierOverlappingEdit,
		})
		appendChangedEntry(&out, item.path, workercompletion.ChangedEntryKindFile)
		out.Conflicts = append(out.Conflicts, api.WorkerMergeConflict{Path: item.path, Reason: api.WorkerPromoteReasonThreeWayUnresolved})
		out.ConflictDigest = append(out.ConflictDigest, api.WorkerPromoteConflictDigest{Path: item.path, ConflictTier: api.WorkerPromoteConflictTierOverlappingEdit, Summary: []string{"L1: conflict"}})
		out.ReadyResolutions = append(out.ReadyResolutions, api.WorkerReadyResolution{
			Path: item.path, Status: api.WorkerPromotePathOutcomeConflict, Action: api.WorkerPromoteResolutionActionKeepBoth, ProposedContent: item.payload,
		})
	}
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if len(proj.NotClean) != 2 || len(proj.ConflictDigest) != 2 {
		t.Fatalf("expected both conflicts in not_clean and conflict_digest: not_clean=%d digest=%d", len(proj.NotClean), len(proj.ConflictDigest))
	}
	if len(proj.ReadyResolutions) != 1 || proj.ReadyResolutions[0].Path != "src/small.go" || proj.ReadyResolutions[0].ProposedContent != smallPayload {
		t.Fatalf("expected only whole small resolution, got %+v", proj.ReadyResolutions)
	}
	if proj.ReadyResolutionsOmitted != 1 {
		t.Fatalf("ready_resolutions_omitted=%d want 1", proj.ReadyResolutionsOmitted)
	}
	if proj.SpillPath == "" {
		t.Fatal("expected spill_path when resolution omitted")
	}
	// Verify complete 220 KB proposal is retained in the JSON spill.
	spillBytes, err := os.ReadFile(tooloutput.DiskPath(hostDir, proj.SpillPath))
	testutil.FailErr(t, "read spill json", err)
	var spill api.WorkerMergeResult
	testutil.FailErr(t, "unmarshal spill json", json.Unmarshal(spillBytes, &spill))
	foundBig := false
	for _, r := range spill.ReadyResolutions {
		if r.Path == "src/big.go" && r.ProposedContent == bigPayload {
			foundBig = true
		}
	}
	if !foundBig {
		t.Fatal("200 KB proposed_content missing from spill JSON")
	}
}

func TestPromotePathsManifestReachabilityAndFlat25(t *testing.T) {
	hostDir := t.TempDir()
	out := api.WorkerMergeResult{
		JobID:          "flat25",
		ResultHandle:   "result-flat25",
		Mode:           "preview",
		Status:         api.WorkerMergeStatusPending,
		SpillHostDir:   hostDir,
		SuggestedPaths: []string{"flat/f01.go", "flat/f02.go"},
	}
	for i := 1; i <= 25; i++ {
		p := fmt.Sprintf("flat/f%02d.go", i)
		out.Paths = append(out.Paths, p)
		out.CleanPaths = append(out.CleanPaths, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeClean})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
	}
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if proj.Changed == nil || len(proj.Changed.Sample) != 24 || proj.Changed.Omitted != 1 {
		t.Fatalf("expected 24 sampled and 1 omitted, got %+v", proj.Changed)
	}
	if !strings.HasPrefix(proj.Changed.PathsRef, "promote-spills/flat25-") || !strings.HasSuffix(proj.Changed.PathsRef, ".paths") {
		t.Fatalf("paths_ref=%q want promote-spills/flat25-<nonce>.paths", proj.Changed.PathsRef)
	}
	if !strings.HasPrefix(proj.SpillPath, "promote-spills/flat25-") || !strings.HasSuffix(proj.SpillPath, ".json") {
		t.Fatalf("spill_path=%q want promote-spills/flat25-<nonce>.json", proj.SpillPath)
	}
	if strings.TrimSuffix(proj.SpillPath, ".json") != strings.TrimSuffix(proj.Changed.PathsRef, ".paths") {
		t.Fatalf("mismatched paired spill keys: %q vs %q", proj.SpillPath, proj.Changed.PathsRef)
	}
	rawManifest, err := os.ReadFile(tooloutput.DiskPath(hostDir, proj.Changed.PathsRef))
	testutil.FailErr(t, "read .paths manifest", err)
	rows, err := parsePromotePathsManifest(string(rawManifest))
	testutil.FailErr(t, "parse .paths manifest", err)
	if len(rows) != 25 {
		t.Fatalf("manifest rows=%d want 25", len(rows))
	}
	for i, r := range rows {
		wantPath := fmt.Sprintf("flat/f%02d.go", i+1)
		if r.Path != wantPath || r.Outcome != api.WorkerPromotePathOutcomeClean || r.Kind != workercompletion.ChangedEntryKindFile {
			t.Fatalf("row %d = %+v want path=%q clean file", i, r, wantPath)
		}
		wantInScope := i < 2
		if r.InScope != wantInScope {
			t.Fatalf("row %d in_scope=%v want %v", i, r.InScope, wantInScope)
		}
	}
}

func TestPromotePathsManifestRoundTripEscapingDecision001(t *testing.T) {
	specialPaths := []string{
		"plain/file.go",
		"dir with spaces/file \"quoted\".txt",
		"tab\tinside/file.txt",
		"newline\ninside/file.txt",
		"cr\rinside/file.txt",
		"crlf\r\ninside/file.txt",
		`backslash\inside/file.txt`,
		`literal\t\n\r\\escapes/file.txt`,
		"all\t\n\r\\combo/日本語/é.go",
		`\leading-and-trailing\`,
	}
	rows := make([]worker.PromotePathManifestRow, 0, len(specialPaths))
	for i, p := range specialPaths {
		rows = append(rows, worker.PromotePathManifestRow{
			Outcome: api.WorkerPromotePathOutcomeClean,
			Kind:    workercompletion.ChangedEntryKindFile,
			InScope: i%2 == 0,
			Path:    p,
		})
	}
	formatted := worker.FormatPromotePathsManifest(rows)
	// Exactly one physical line per entry (no embedded CR or extra LF).
	if strings.Contains(formatted, "\r") {
		t.Fatalf("formatted manifest contains raw CR: %q", formatted)
	}
	lines := strings.Split(strings.TrimSuffix(formatted, "\n"), "\n")
	if len(lines) != len(rows) {
		t.Fatalf("physical lines=%d want %d", len(lines), len(rows))
	}
	for i, line := range lines {
		if fields := strings.Split(line, "\t"); len(fields) != 4 {
			t.Fatalf("line %d has %d tab-separated fields, want 4: %q", i, len(fields), line)
		}
	}
	parsed, err := parsePromotePathsManifest(formatted)
	testutil.FailErr(t, "ParsePromotePathsManifest", err)
	if len(parsed) != len(rows) {
		t.Fatalf("parsed=%d want %d", len(parsed), len(rows))
	}
	for i := range rows {
		if parsed[i] != rows[i] {
			t.Fatalf("row %d round-trip mismatch: got %+v want %+v", i, parsed[i], rows[i])
		}
	}
}

func TestPromotePathsManifestRealFilesystemBoundaryDecision001(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX filename characters test")
	}
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-boundary")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))

	// Create 26 files so changed.omitted > 0 triggers .paths manifest write,
	// including files with tab, newline, CR, and backslash in their real OS names.
	specialNames := []string{
		"a\tb.txt",
		"c\nd.txt",
		"e\rf.txt",
		`g\h.txt`,
		`lit\t\n\r\\.txt`,
	}
	for _, name := range specialNames {
		testutil.FailErr(t, "write special file", os.WriteFile(filepath.Join(branch, name), []byte("data\n"), 0o644))
	}
	for i := 0; i < 22; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		testutil.FailErr(t, "write ordinary file", os.WriteFile(filepath.Join(branch, name), []byte("data\n"), 0o644))
	}

	task := &api.WorkerTask{
		ID:                    "job-boundary",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	dataDir := t.TempDir()
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject:  mergeRejectFmt(t),
		DataDir: dataDir,
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-boundary", "hunks", nil)
	testutil.FailErr(t, "PreviewForSession", err)
	out.ResultHandle = "result-boundary"
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if proj.Changed == nil || proj.Changed.PathsRef == "" {
		t.Fatalf("expected paths_ref on 27 changed files, got %+v", proj.Changed)
	}
	hostDir := project.HostDataDir(dataDir, testdbseed.DefaultProjectID)
	raw, err := os.ReadFile(tooloutput.DiskPath(hostDir, proj.Changed.PathsRef))
	testutil.FailErr(t, "read .paths", err)
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != len(out.PathStatus) {
		t.Fatalf("physical lines=%d want %d", len(lines), len(out.PathStatus))
	}
	parsed, err := parsePromotePathsManifest(string(raw))
	testutil.FailErr(t, "ParsePromotePathsManifest", err)
	gotPaths := make(map[string]bool, len(parsed))
	for _, r := range parsed {
		gotPaths[r.Path] = true
	}
	for _, name := range specialNames {
		if !gotPaths[name] {
			t.Fatalf("special OS filename %q missing after .paths round-trip (got %v)", name, gotPaths)
		}
	}
}

func TestPreviewOverlayDescendantSelectionAndPrefixNonMatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-desc")
	files := []string{
		".build/debug/a.o",
		".build/debug/b.o",
		".build/release/c.o",
		"out/keep.go",
		"output/x.go",
		"src/auth/login.go",
		"src/auth/sub/token.go",
	}
	for _, rel := range files {
		abs := filepath.Join(branch, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(abs, []byte("branch\n"), 0o644))
	}

	task := &api.WorkerTask{
		ID:                    "job-desc",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject:  mergeRejectFmt(t),
		DataDir: t.TempDir(),
	}

	// 1. Folder ".build" selects all 3 descendants and groups by next segment ("debug", "release").
	outBuild, err := svc.PreviewForSession(ctx, "parent-1", "job-desc", "hunks", []string{".build"})
	testutil.FailErr(t, "PreviewForSession(.build)", err)
	if len(outBuild.Paths) != 3 {
		t.Fatalf(".build paths=%v want 3", outBuild.Paths)
	}
	projBuild := mustProjectOverlay(t, outBuild)
	if projBuild.Changed == nil || projBuild.Changed.Files != 3 {
		t.Fatalf(".build changed=%+v", projBuild.Changed)
	}
	segs := map[string]int{}
	for _, g := range projBuild.Changed.Groups {
		segs[g.Segment] = g.Files
	}
	if segs["debug"] != 2 || segs["release"] != 1 {
		t.Fatalf("expected next-level grouping debug=2 release=1, got %v", segs)
	}

	// 2. Sibling prefix non-match: "out" selects "out/keep.go" and NOT "output/x.go".
	outOut, err := svc.PreviewForSession(ctx, "parent-1", "job-desc", "hunks", []string{"out"})
	testutil.FailErr(t, "PreviewForSession(out)", err)
	if len(outOut.Paths) != 1 || outOut.Paths[0] != "out/keep.go" {
		t.Fatalf("out selected %v want [out/keep.go]", outOut.Paths)
	}

	// 3. Exact file selection.
	outFile, err := svc.PreviewForSession(ctx, "parent-1", "job-desc", "hunks", []string{"src/auth/login.go"})
	testutil.FailErr(t, "PreviewForSession(file)", err)
	if len(outFile.Paths) != 1 || outFile.Paths[0] != "src/auth/login.go" {
		t.Fatalf("file selected %v", outFile.Paths)
	}

	// 4. Folder not itself an entry ("src/auth") selects both descendants.
	outAuth, err := svc.PreviewForSession(ctx, "parent-1", "job-desc", "hunks", []string{"src/auth/"})
	testutil.FailErr(t, "PreviewForSession(src/auth/)", err)
	if len(outAuth.Paths) != 2 {
		t.Fatalf("src/auth/ selected %v want 2", outAuth.Paths)
	}

	// 5. Unmatched path returns OVERLAY_PROMOTE_NO_PATHS.
	_, err = svc.PreviewForSession(ctx, "parent-1", "job-desc", "hunks", []string{"does-not-exist"})
	if err == nil || !strings.Contains(err.Error(), policycode.OverlayPromoteNoPaths.String()) {
		t.Fatalf("expected OVERLAY_PROMOTE_NO_PATHS, got %v", err)
	}
}

func TestPromoteRejectionsBoundedI11(t *testing.T) {
	fmtReject := mergeRejectFmt(t)

	for _, count := range []int{1, 100, 10000} {
		for _, longPath := range []bool{false, true} {
			paths := make([]string, count)
			for i := 0; i < count; i++ {
				if longPath {
					paths[i] = fmt.Sprintf("deep/%s/f%05d.go", strings.Repeat("a", 4080), i)
				} else {
					paths[i] = fmt.Sprintf("pkg/mod/file_%05d.go", i)
				}
			}
			sample, omitted := worker.BoundRejectPathList(paths)
			if len(sample) > worker.MaxRejectPathList {
				t.Fatalf("I11 violated: sample len %d > %d", len(sample), worker.MaxRejectPathList)
			}
			joined := strings.Join(sample, ", ")
			if len(joined) > worker.MaxRejectPathListBytes {
				t.Fatalf("I11 violated: joined bytes %d > %d", len(joined), worker.MaxRejectPathListBytes)
			}
			if len(sample)+omitted != count {
				t.Fatalf("I3 violated: sample(%d)+omitted(%d) != %d", len(sample), omitted, count)
			}

			// Render OVERLAY_PROMOTE_CONFLICT through OAR.
			errConflict := toolrejection.FormatDecisionReject(policycode.OverlayPromoteConflict, map[string]any{
				"overlay_id":     "result-1",
				"worker":         "worker-a",
				"conflict_count": count,
				"paths":          sample,
				"paths_omitted":  omitted,
				"spill_path":     "promote-spills/job-1.json",
			}, fmtReject)
			if errConflict == nil {
				t.Fatal("expected rejection error")
			}
			if len(errConflict.Error()) > maxPromoteRejectRenderedBytes {
				t.Fatalf("I11 violated on OVERLAY_PROMOTE_CONFLICT (count=%d, long=%v): len=%d > %d",
					count, longPath, len(errConflict.Error()), maxPromoteRejectRenderedBytes)
			}

			// Render OVERLAY_PROMOTE_NO_PATHS through OAR.
			errNoPaths := toolrejection.FormatDecisionReject(policycode.OverlayPromoteNoPaths, map[string]any{
				"overlay_id":              "result-1",
				"worker":                  "worker-a",
				"remaining_overlay_paths": sample,
			}, fmtReject)
			if errNoPaths == nil {
				t.Fatal("expected rejection error")
			}
			if len(errNoPaths.Error()) > maxPromoteRejectRenderedBytes {
				t.Fatalf("I11 violated on OVERLAY_PROMOTE_NO_PATHS (count=%d, long=%v): len=%d > %d",
					count, longPath, len(errNoPaths.Error()), maxPromoteRejectRenderedBytes)
			}
		}
	}
}

func TestBR02RenderReceipts(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("BR02_RECEIPT_DIR"))
	hostDir := t.TempDir()
	fmtReject := mergeRejectFmt(t)

	writeReceipt := func(name, content string) {
		if outDir == "" {
			return
		}
		testutil.FailErr(t, "mkdir receipts", os.MkdirAll(outDir, 0o755))
		testutil.FailErr(t, "write receipt "+name, os.WriteFile(filepath.Join(outDir, name), []byte(content), 0o644))
	}

	// 1. Preview & receipt at 8 and 3,574 entries with 0 and 3 conflicts.
	for _, spec := range []struct {
		name      string
		mode      string
		status    api.WorkerMergeStatus
		clean     int
		conflicts int
	}{
		{"preview-8-clean.json", "preview", api.WorkerMergeStatusPending, 8, 0},
		{"preview-8-3conflicts.json", "preview", api.WorkerMergeStatusPending, 5, 3},
		{"receipt-8-clean.json", "merge", api.WorkerMergeStatusMerged, 8, 0},
		{"preview-3574-clean.json", "preview", api.WorkerMergeStatusPending, 3574, 0},
		{"preview-3574-3conflicts.json", "preview", api.WorkerMergeStatusPending, 3571, 3},
		{"receipt-3574-clean.json", "merge", api.WorkerMergeStatusMerged, 3574, 0},
	} {
		out := makeSyntheticMergeResult(spec.mode, spec.status, spec.clean, spec.conflicts, 0, 32, 120, hostDir, strings.TrimSuffix(spec.name, ".json"))
		proj := mustProjectOverlay(t, out)
		raw := assertOverlayResultInvariants(t, out, proj)
		pretty, err := json.MarshalIndent(proj, "", "  ")
		testutil.FailErr(t, "indent", err)
		writeReceipt(spec.name, fmt.Sprintf("// serialized_bytes=%d\n%s\n", len(raw), string(pretty)))
		if spec.name == "preview-3574-3conflicts.json" && proj.Changed != nil && proj.Changed.PathsRef != "" {
			manifestRaw, err := os.ReadFile(tooloutput.DiskPath(hostDir, proj.Changed.PathsRef))
			testutil.FailErr(t, "read manifest", err)
			lines := strings.Split(strings.TrimSuffix(string(manifestRaw), "\n"), "\n")
			head := lines
			if len(head) > 15 {
				head = head[:15]
			}
			writeReceipt("manifest-3574-head.paths", strings.Join(head, "\n")+"\n")
		}
	}

	// 2. Oversized 200 KB resolution.
	outBig := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 100, 1, 0, 32, 200<<10, hostDir, "oversized-200kb")
	projBig := mustProjectOverlay(t, outBig)
	rawBig := assertOverlayResultInvariants(t, outBig, projBig)
	prettyBig, _ := json.MarshalIndent(projBig, "", "  ")
	writeReceipt("preview-oversized-200kb.json", fmt.Sprintf("// serialized_bytes=%d\n%s\n", len(rawBig), string(prettyBig)))

	// 3. Bounded rejections at 1 and 10,000 paths.
	for _, count := range []int{1, 10000} {
		paths := make([]string, count)
		for i := 0; i < count; i++ {
			paths[i] = fmt.Sprintf("pkg/mod/file_%05d.go", i)
		}
		sample, omitted := worker.BoundRejectPathList(paths)
		errC := toolrejection.FormatDecisionReject(policycode.OverlayPromoteConflict, map[string]any{
			"overlay_id":     "result-1",
			"worker":         "worker-a",
			"conflict_count": count,
			"paths":          sample,
			"paths_omitted":  omitted,
			"spill_path":     "promote-spills/job-1.json",
		}, fmtReject)
		writeReceipt(fmt.Sprintf("reject-conflict-%d.txt", count), fmt.Sprintf("bytes=%d\n\n%s\n", len(errC.Error()), errC.Error()))

		errN := toolrejection.FormatDecisionReject(policycode.OverlayPromoteNoPaths, map[string]any{
			"overlay_id":              "result-1",
			"worker":                  "worker-a",
			"remaining_overlay_paths": sample,
		}, fmtReject)
		writeReceipt(fmt.Sprintf("reject-no-paths-%d.txt", count), fmt.Sprintf("bytes=%d\n\n%s\n", len(errN.Error()), errN.Error()))
	}
}

func TestTwoFilteredPreviewsOfSameOverlayDoNotOverwriteSpills(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-two-views")
	for i := 0; i < 26; i++ {
		for _, folder := range []string{"alpha", "beta"} {
			abs := filepath.Join(branch, folder, fmt.Sprintf("f%02d.go", i))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "write", os.WriteFile(abs, []byte(folder+"\n"), 0o644))
		}
	}
	task := &api.WorkerTask{
		ID:                    "job-two-views",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"alpha/**"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	dataDir := t.TempDir()
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject:  mergeRejectFmt(t),
		DataDir: dataDir,
	}

	outAlpha, err := svc.PreviewForSession(ctx, "parent-1", "job-two-views", "hunks", []string{"alpha"})
	testutil.FailErr(t, "PreviewForSession(alpha)", err)
	projAlpha := mustProjectOverlay(t, outAlpha)
	assertOverlayResultInvariants(t, outAlpha, projAlpha)

	outBeta, err := svc.PreviewForSession(ctx, "parent-1", "job-two-views", "hunks", []string{"beta"})
	testutil.FailErr(t, "PreviewForSession(beta)", err)
	projBeta := mustProjectOverlay(t, outBeta)
	assertOverlayResultInvariants(t, outBeta, projBeta)

	if projAlpha.SpillPath == "" || projBeta.SpillPath == "" {
		t.Fatalf("expected spill paths on both previews: alpha=%q beta=%q", projAlpha.SpillPath, projBeta.SpillPath)
	}
	if projAlpha.SpillPath == projBeta.SpillPath {
		t.Fatalf("two previews of same overlay reused identical spill_path %q", projAlpha.SpillPath)
	}
	if projAlpha.Changed.PathsRef == projBeta.Changed.PathsRef {
		t.Fatalf("two previews of same overlay reused identical paths_ref %q", projAlpha.Changed.PathsRef)
	}

	hostDir := project.HostDataDir(dataDir, testdbseed.DefaultProjectID)
	for _, check := range []struct {
		name   string
		proj   worker.OverlayToolResult
		prefix string
		scope  bool
	}{
		{"alpha", projAlpha, "alpha/", true},
		{"beta", projBeta, "beta/", false},
	} {
		rawPaths, err := os.ReadFile(tooloutput.DiskPath(hostDir, check.proj.Changed.PathsRef))
		testutil.FailErr(t, "read .paths "+check.name, err)
		rows, err := parsePromotePathsManifest(string(rawPaths))
		testutil.FailErr(t, "parse .paths "+check.name, err)
		if len(rows) != 26 {
			t.Fatalf("%s manifest rows=%d want 26", check.name, len(rows))
		}
		for _, r := range rows {
			if !strings.HasPrefix(r.Path, check.prefix) || r.Outcome != api.WorkerPromotePathOutcomeClean || r.InScope != check.scope {
				t.Fatalf("%s manifest row mismatch: %+v", check.name, r)
			}
		}
		rawJSON, err := os.ReadFile(tooloutput.DiskPath(hostDir, check.proj.SpillPath))
		testutil.FailErr(t, "read .json "+check.name, err)
		var spill api.WorkerMergeResult
		testutil.FailErr(t, "unmarshal .json "+check.name, json.Unmarshal(rawJSON, &spill))
		if len(spill.Paths) != 26 || !strings.HasPrefix(spill.Paths[0], check.prefix) {
			t.Fatalf("%s spill JSON paths=%v", check.name, spill.Paths)
		}
	}
}

func TestSpillFailureOverCapPreviewAndCommittedPromote(t *testing.T) {
	hostDir := t.TempDir()

	// 1. Preview over configured spill cap: must return a bounded actionable error
	// instead of an apparently successful shortened preview with no spill.
	outPreview := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 40, 0, 0, 32, 0, hostDir, "overcap-preview")
	outPreview.SpillMaxBytes = 64
	_, err := worker.ProjectOverlayToolResult(outPreview)
	if err == nil {
		t.Fatal("expected error when preview spill exceeds cap")
	}
	if len(err.Error()) > 512 || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("expected bounded actionable cap error, got %q", err.Error())
	}

	// 2. Post-mutation committed promote over spill cap: must keep merge_status=merged,
	// advertise no nonexistent spill_path/paths_ref, and explain clearly in error.
	outMerge := makeSyntheticMergeResult("merge", api.WorkerMergeStatusMerged, 40, 0, 0, 32, 0, hostDir, "overcap-merge")
	outMerge.SpillMaxBytes = 64
	projMerge, err := worker.ProjectOverlayToolResult(outMerge)
	testutil.FailErr(t, "committed promote should not return ambiguous error", err)
	assertOverlayResultInvariants(t, outMerge, projMerge)
	if projMerge.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", projMerge.Status)
	}
	if projMerge.SpillPath != "" {
		t.Fatalf("spill_path=%q must be empty when spill write failed", projMerge.SpillPath)
	}
	if projMerge.Changed != nil && projMerge.Changed.PathsRef != "" {
		t.Fatalf("paths_ref=%q must be empty when spill write failed", projMerge.Changed.PathsRef)
	}
	if !strings.Contains(projMerge.Error, "promotion succeeded") {
		t.Fatalf("expected unambiguous post-mutation error note, got %q", projMerge.Error)
	}
}

func TestSpillFailureSecondWritePreviewAndCommittedPromote(t *testing.T) {
	hostDir := t.TempDir()

	// Pre-create a directory at the .paths target so the first write (.json) succeeds
	// and the second write (.paths) fails.
	spillID := "second-write-fail"
	pathsAbs := tooloutput.DiskPath(hostDir, tooloutput.PromoteSpillPathsRelPath(spillID))
	testutil.FailErr(t, "mkdir blocking .paths target", os.MkdirAll(pathsAbs, 0o755))

	// 1. Preview: must fail with bounded error and clean up the orphaned .json file.
	outPreview := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 40, 0, 0, 32, 0, hostDir, "sw-preview")
	outPreview.SpillID = spillID
	_, err := worker.ProjectOverlayToolResult(outPreview)
	if err == nil {
		t.Fatal("expected error when second write (.paths) fails on preview")
	}
	jsonAbs := tooloutput.DiskPath(hostDir, tooloutput.PromoteSpillRelPath(spillID))
	if _, statErr := os.Stat(jsonAbs); !os.IsNotExist(statErr) {
		t.Fatalf("expected orphaned .json spill %q to be removed on .paths failure, statErr=%v", jsonAbs, statErr)
	}

	// 2. Committed promote: keeps merge_status=merged, clears unreadable paths_ref,
	// and states unambiguously that promotion succeeded while manifest write failed.
	outMerge := makeSyntheticMergeResult("merge", api.WorkerMergeStatusMerged, 40, 0, 0, 32, 0, hostDir, "sw-merge")
	outMerge.SpillID = spillID
	projMerge, err := worker.ProjectOverlayToolResult(outMerge)
	testutil.FailErr(t, "committed promote should not return ambiguous error on .paths failure", err)
	assertOverlayResultInvariants(t, outMerge, projMerge)
	if projMerge.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", projMerge.Status)
	}
	if projMerge.Changed != nil && projMerge.Changed.PathsRef != "" {
		t.Fatalf("paths_ref=%q must be empty when .paths write failed", projMerge.Changed.PathsRef)
	}
	if !strings.Contains(projMerge.Error, "promotion succeeded") {
		t.Fatalf("expected unambiguous post-mutation note, got %q", projMerge.Error)
	}
}

func TestGroupsOmittedTriggersSpillEvenWhenAllPathsFitInSample(t *testing.T) {
	hostDir := t.TempDir()
	// 13 distinct top-level folders, 1 file each: all 13 paths fit in Sample (cap 24,
	// so changed.Omitted == 0), but 13 > MaxChangedPathGroups (12) so GroupsOmitted == 1.
	out := api.WorkerMergeResult{
		JobID:        "groups-omitted",
		ResultHandle: "result-groups-omitted",
		Mode:         "preview",
		Status:       api.WorkerMergeStatusPending,
		SpillHostDir: hostDir,
	}
	for i := 0; i < 13; i++ {
		p := fmt.Sprintf("dir%02d/file.go", i)
		out.Paths = append(out.Paths, p)
		out.CleanPaths = append(out.CleanPaths, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeClean})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
	}
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if proj.Changed == nil || proj.Changed.Omitted != 0 || proj.Changed.GroupsOmitted != 1 {
		t.Fatalf("expected omitted=0 groups_omitted=1, got %+v", proj.Changed)
	}
	if proj.SpillPath == "" || proj.Changed.PathsRef == "" {
		t.Fatalf("GroupsOmitted > 0 must trigger spill_path and paths_ref: spill=%q paths_ref=%q", proj.SpillPath, proj.Changed.PathsRef)
	}
}

func TestShrinkPriority1AccountsForSourceEvidenceRefsAndNestedChangedCeiling(t *testing.T) {
	hostDir := t.TempDir()

	// 1. Huge SourceEvidence.EvidenceRefs forcing Priority 1 shrinking must account
	// for every omitted ref in SourceEvidenceRefsOmitted.
	out := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 30, 0, 0, 150, 0, hostDir, "ev-refs")
	refs := make([]string, 40)
	for i := range refs {
		refs[i] = fmt.Sprintf("ref-%02d-%s", i, strings.Repeat("r", 600))
	}
	out.SourceEvidence = &api.WorkerSourceEvidence{
		Kind:         "source_validation",
		Status:       "satisfied",
		EvidenceRefs: refs,
	}
	proj := mustProjectOverlay(t, out)
	assertOverlayResultInvariants(t, out, proj)
	if proj.SourceEvidenceRefsOmitted == 0 {
		t.Fatalf("expected SourceEvidenceRefsOmitted > 0 when huge evidence refs shrink Priority 1")
	}

	// 2. Nested changed summary near 4,096 bytes before paths_ref must still be <= 4,096
	// bytes AFTER paths_ref is attached, with I3 exactness preserved.
	outNear := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 40, 0, 0, 190, 0, hostDir, "near-4096-changed")
	projNear := mustProjectOverlay(t, outNear)
	assertOverlayResultInvariants(t, outNear, projNear)
	if projNear.Changed == nil || projNear.Changed.PathsRef == "" {
		t.Fatalf("expected paths_ref on near-4096 changed summary")
	}
}

func TestOmissionWithMissingSpillStorageFailsExplicitly(t *testing.T) {
	// Preview with omission and empty hostDataDir must NOT silently succeed.
	outPreview := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 40, 0, 0, 32, 0, "", "no-host-dir")
	_, err := worker.ProjectOverlayToolResult(outPreview)
	if err == nil {
		t.Fatal("expected explicit persistence-failure error when hostDataDir is empty on omitted preview")
	}
	if !strings.Contains(err.Error(), "spill storage unavailable") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Preview with omission and empty JobID/ResultHandle must NOT silently succeed.
	outNoID := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 40, 0, 0, 32, 0, t.TempDir(), "")
	outNoID.JobID = ""
	outNoID.ResultHandle = ""
	_, err = worker.ProjectOverlayToolResult(outNoID)
	if err == nil {
		t.Fatal("expected explicit persistence-failure error when spill ID is empty on omitted preview")
	}

	// Committed merge with empty hostDataDir preserves merge_status=merged and explains spill failure.
	outMerge := makeSyntheticMergeResult("merge", api.WorkerMergeStatusMerged, 40, 0, 0, 32, 0, "", "no-host-dir-merge")
	projMerge, err := worker.ProjectOverlayToolResult(outMerge)
	testutil.FailErr(t, "committed merge should not return bare error", err)
	assertOverlayResultInvariants(t, outMerge, projMerge)
	if projMerge.Status != api.WorkerMergeStatusMerged || !strings.Contains(projMerge.Error, "promotion succeeded") {
		t.Fatalf("expected merged status with post-mutation spill warning, got status=%q err=%q", projMerge.Status, projMerge.Error)
	}
}

func TestPartialPromotionSpillFailurePreservesAppliedAndWarnsNoWholesaleRetry(t *testing.T) {
	hostDir := t.TempDir()
	// Partial promotion: 30 paths applied, 5 paths still pending conflict, overall Status=pending.
	out := makeSyntheticMergeResult("merge", api.WorkerMergeStatusPending, 0, 5, 0, 32, 128, hostDir, "partial-promote")
	for i := 0; i < 30; i++ {
		p := fmt.Sprintf("src/applied/a%02d.go", i)
		out.Paths = append(out.Paths, p)
		out.Applied = append(out.Applied, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
	}
	out.SpillMaxBytes = 64 // force spill failure

	proj, err := worker.ProjectOverlayToolResult(out)
	testutil.FailErr(t, "partial promotion must return receipt preserving applied paths, not bare error", err)
	assertOverlayResultInvariants(t, out, proj)
	if proj.Status != api.WorkerMergeStatusPending {
		t.Fatalf("status=%q want pending", proj.Status)
	}
	if proj.StatusCounts[api.WorkerPromotePathOutcomeApplied] != 30 {
		t.Fatalf("status_counts[applied]=%d want 30", proj.StatusCounts[api.WorkerPromotePathOutcomeApplied])
	}
	if proj.SpillPath != "" || (proj.Changed != nil && proj.Changed.PathsRef != "") {
		t.Fatalf("must not advertise unreadable spill refs: spill=%q paths_ref=%q", proj.SpillPath, proj.Changed.PathsRef)
	}
	if !strings.Contains(proj.Error, "partial promotion applied 30 path(s)") || !strings.Contains(proj.Error, "do not retry wholesale") {
		t.Fatalf("expected unambiguous partial-promotion warning, got %q", proj.Error)
	}
}

func TestNearlyFullPromotionReceiptSpillFailureStaysWithin16KiBAndFullSpillID(t *testing.T) {
	hostDir := t.TempDir()
	// Pack receipt near 16 KiB with many conflicts + applied paths, then force spill failure
	// so appending the failure note requires refitting the final response.
	out := makeSyntheticMergeResult("merge", api.WorkerMergeStatusPending, 0, 80, 0, 120, 200, hostDir, "nearly-full")
	for i := 0; i < 10; i++ {
		p := fmt.Sprintf("src/applied/a%02d.go", i)
		out.Paths = append(out.Paths, p)
		out.Applied = append(out.Applied, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKindFile)
	}
	out.SpillMaxBytes = 64
	proj, err := worker.ProjectOverlayToolResult(out)
	testutil.FailErr(t, "nearly-full partial promotion receipt", err)
	raw := assertOverlayResultInvariants(t, out, proj)
	if len(raw) > worker.MaxOverlayResultBytes {
		t.Fatalf("final error receipt exceeded 16 KiB: %d", len(raw))
	}

	// Verify full collision-resistant 128-bit (32 hex char) nonce on normal spill IDs.
	outNormal := makeSyntheticMergeResult("preview", api.WorkerMergeStatusPending, 30, 0, 0, 32, 0, hostDir, "fullid")
	projNormal := mustProjectOverlay(t, outNormal)
	nonce := strings.TrimSuffix(strings.TrimPrefix(projNormal.SpillPath, "promote-spills/fullid-"), ".json")
	if len(nonce) != 32 {
		t.Fatalf("expected 32-hex-char 128-bit collision-resistant spill nonce, got %q (len %d)", nonce, len(nonce))
	}
}

func TestOverlayToolResultFileAndDirStatusCounts(t *testing.T) {
	hostDir := t.TempDir()
	out := api.WorkerMergeResult{
		JobID:          "row6-counts",
		ResultHandle:   "result-row6-counts",
		Mode:           "merge",
		Status:         api.WorkerMergeStatusMerged,
		SpillHostDir:   hostDir,
		SuggestedPaths: []string{"src/**"},
	}
	addEntry := func(p string, outcome api.WorkerPromotePathOutcome, kind string) {
		out.Paths = append(out.Paths, p)
		out.PathStatus = append(out.PathStatus, api.WorkerPromotePathStatus{Path: p, Status: outcome})
		appendChangedEntry(&out, p, workercompletion.ChangedEntryKind(kind))
		if outcome == api.WorkerPromotePathOutcomeApplied {
			out.Applied = append(out.Applied, p)
		}
	}

	// Row 6 shape: 8 applied files + 1 applied directory = 9 applied entries;
	// 3,565 dropped files + 1,061 dropped directories = 4,626 dropped entries.
	addEntry("src", api.WorkerPromotePathOutcomeApplied, "directory")
	for i := 0; i < 8; i++ {
		addEntry(fmt.Sprintf("src/file_%02d.go", i), api.WorkerPromotePathOutcomeApplied, "file")
	}
	for i := 0; i < 1061; i++ {
		addEntry(fmt.Sprintf(".build/dir_%04d", i), api.WorkerPromotePathOutcome("dropped"), "directory")
	}
	for i := 0; i < 3565; i++ {
		addEntry(fmt.Sprintf(".build/dir_%04d/obj_%04d.o", i%1061, i), api.WorkerPromotePathOutcome("dropped"), "file")
	}

	proj := mustProjectOverlay(t, out)
	raw := assertOverlayResultInvariants(t, out, proj)
	if len(raw) > worker.MaxOverlayResultBytes {
		t.Fatalf("receipt len=%d > %d", len(raw), worker.MaxOverlayResultBytes)
	}
	if proj.StatusCounts[api.WorkerPromotePathOutcomeApplied] != 9 || proj.StatusCounts[api.WorkerPromotePathOutcome("dropped")] != 4626 {
		t.Fatalf("status_counts=%v want applied=9 dropped=4626", proj.StatusCounts)
	}
	if proj.FileStatusCounts[api.WorkerPromotePathOutcomeApplied] != 8 || proj.FileStatusCounts[api.WorkerPromotePathOutcome("dropped")] != 3565 {
		t.Fatalf("file_status_counts=%v want applied=8 dropped=3565", proj.FileStatusCounts)
	}
	if proj.DirStatusCounts[api.WorkerPromotePathOutcomeApplied] != 1 || proj.DirStatusCounts[api.WorkerPromotePathOutcome("dropped")] != 1061 {
		t.Fatalf("dir_status_counts=%v want applied=1 dropped=1061", proj.DirStatusCounts)
	}
}

func decodePromoteManifestPath(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("dangling escape in promote path manifest")
		}
		switch s[i] {
		case '\\':
			b.WriteByte('\\')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		default:
			return "", fmt.Errorf("unknown escape \\%c in promote path manifest", s[i])
		}
	}
	return b.String(), nil
}

func parsePromotePathsManifest(raw string) ([]worker.PromotePathManifestRow, error) {
	if raw == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	rows := make([]worker.PromotePathManifestRow, 0, len(lines))
	for i, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 4 {
			return nil, fmt.Errorf("manifest line %d: expected 4 tab-separated fields, got %d", i+1, len(parts))
		}
		if parts[2] != "0" && parts[2] != "1" {
			return nil, fmt.Errorf("manifest line %d: invalid in_scope %q", i+1, parts[2])
		}
		decoded, err := decodePromoteManifestPath(parts[3])
		if err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", i+1, err)
		}
		rows = append(rows, worker.PromotePathManifestRow{
			Outcome: api.WorkerPromotePathOutcome(parts[0]),
			Kind:    workercompletion.ChangedEntryKind(parts[1]),
			InScope: parts[2] == "1",
			Path:    decoded,
		})
	}
	return rows, nil
}

func TestOverlayProjectionRefusesUndeclaredEntryKinds(t *testing.T) {
	for _, kind := range []string{"", "socket"} {
		out := api.WorkerMergeResult{ResultHandle: "overlay-1", Mode: "preview", Paths: []string{"a", "b"}}
		appendChangedEntry(&out, "a", workercompletion.ChangedEntryKindFile)
		out.AddChangedEntry("b", kind, false)
		if _, err := worker.ProjectOverlayToolResult(out); err == nil {
			t.Fatalf("projected kind %q", kind)
		}
	}
}

func TestUnknownWorkerNamesInFullPromotionResult(t *testing.T) {
	host := t.TempDir()
	names := make([]string, worker.MaxOverlayHandleList+3)
	for i := range names {
		names[i] = fmt.Sprintf("editor-%03d", i)
	}
	out := api.WorkerMergeResult{
		Mode: "preview", ResultHandle: "r-1", SpillHostDir: host, PromoteOrder: api.WorkerPromoteOrderUnknown,
		UnknownOverlap: &api.WorkerUnknownOverlap{Workers: names, UnnamedCount: 2},
	}
	proj := mustProjectOverlay(t, out)
	got := proj.UnknownOverlap
	if got == nil || got.UnnamedCount != 2 || got.WorkersOmitted != 3 || !slices.Equal(got.Workers, names[:worker.MaxOverlayHandleList]) {
		t.Fatalf("projection %+v", got)
	}
	session := projectpaths.NewReadSession(nil, tools.ToolContext{Host: tools.InvocationHost{HostDataDir: host}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "primary", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "primary"}})
	defer session.Close()
	resolved, err := session.Resolve(t.Context(), proj.SpillPath)
	testutil.FailErr(t, "resolve full receipt", err)
	f, err := session.Open(t.Context(), resolved)
	testutil.FailErr(t, "open full receipt", err)
	defer func() { _ = f.Close() }()
	var full api.WorkerMergeResult
	testutil.FailErr(t, "decode full receipt", json.NewDecoder(f).Decode(&full))
	all := full.UnknownOverlap
	if all == nil || all.UnnamedCount != 2 || all.WorkersOmitted != 0 || !slices.Equal(all.Workers, names) || len(all.Workers) != len(got.Workers)+got.WorkersOmitted {
		t.Fatalf("full receipt %+v", all)
	}
}
