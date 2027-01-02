package execution

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The recorder fails a selected invocation to model a partial scan.
type chunkRecorder struct {
	mu      sync.Mutex
	batches [][]string
	failOn  int
}

func (r *chunkRecorder) ID() string { return "chunky" }
func (r *chunkRecorder) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySAST}
}
func (r *chunkRecorder) Run(_ context.Context, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batches = append(r.batches, append([]string(nil), req.Paths...))
	if r.failOn > 0 && len(r.batches) == r.failOn {
		return nil, errors.New("engine crashed")
	}
	findings := make([]api.SecurityFinding, 0, len(req.Paths))
	for _, p := range req.Paths {
		findings = append(findings, api.SecurityFinding{RuleID: "r", Locations: []api.SecurityFindingLocation{{URI: p}}})
	}
	return &scanoutput.Result{ScannedPaths: req.Paths, FindingsCount: len(findings), Findings: findings, SecretIdentities: []scanoutput.SecretIdentity{{FindingIndex: 0, ValueFingerprint: "private-hash"}}, Raw: map[string]any{"engine": "chunky"}}, nil
}

func newChunkRunner(t *testing.T, engine *chunkRecorder, chunk int) (*Runner, *api.CodeScan) {
	t.Helper()
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "chunks.db"))
	reg := &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{engine}}
	runner := NewRunner(store, reg, nil, scancfg.DefaultRunnerConfig(), nil)
	runner.ChunkFiles = chunk
	runner.DataDir = t.TempDir()
	job := &api.CodeScan{ID: "scan-1", CanonicalPath: t.TempDir(), ScannerID: engine.ID(), Categories: engine.Categories(), ScanClaim: api.ScanClaim{ClaimToken: "token"}, Status: api.CodeScanStatusRunning}
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), *job, nil, ""))
	return runner, job
}

func paths(n int) []string {
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, fmt.Sprintf("src/f%03d.go", i))
	}
	return out
}

func TestRunInChunksMergesBoundedInvocations(t *testing.T) {
	engine := &chunkRecorder{}
	runner, job := newChunkRunner(t, engine, 4)
	result, err := runner.runInChunks(t.Context(), job, scanbase.ScanRequest{ProjectDir: job.CanonicalPath, ScannerID: engine.ID(), Paths: paths(10)})
	testutil.FailErr(t, "run in chunks", err)
	if len(engine.batches) != 3 || len(engine.batches[0]) != 4 || len(engine.batches[2]) != 2 {
		t.Fatalf("batches = %v, want 4,4,2", engine.batches)
	}
	if result.FindingsCount != 10 || len(result.Findings) != 10 || len(result.ScannedPaths) != 10 {
		t.Fatalf("merged result = %+v", result)
	}
	if result.Raw != nil {
		t.Fatal("engine raw output does not merge across invocations")
	}
	if _, err := os.Stat(runner.chunkDir(t.Context(), job)); !os.IsNotExist(err) {
		t.Fatal("kept chunks are removed once the scan completes")
	}
}

func TestRunInChunksResumesFromKeptChunksAfterAFailure(t *testing.T) {
	engine := &chunkRecorder{failOn: 2}
	runner, job := newChunkRunner(t, engine, 4)
	req := scanbase.ScanRequest{ProjectDir: job.CanonicalPath, ScannerID: engine.ID(), Paths: paths(10)}
	if _, err := runner.runInChunks(t.Context(), job, req); err == nil {
		t.Fatal("the second invocation was told to fail")
	}
	kept, err := os.ReadDir(runner.chunkDir(t.Context(), job))
	testutil.FailErr(t, "list kept chunks", err)
	if len(kept) != 1 || kept[0].Name() != "0.json" {
		t.Fatalf("kept = %v, want the first chunk only", kept)
	}
	engine.failOn = 0
	result, err := runner.runInChunks(t.Context(), job, req)
	testutil.FailErr(t, "resume", err)
	if len(engine.batches) != 4 {
		t.Fatalf("invocations = %d, want 4: the first chunk was not run again", len(engine.batches))
	}
	if len(result.SecretIdentities) != 3 || result.SecretIdentities[0].ValueFingerprint != "private-hash" || result.SecretIdentities[1].FindingIndex != 4 || result.SecretIdentities[2].FindingIndex != 8 {
		t.Fatalf("resumed secret identities lost or misaligned: %+v", result.SecretIdentities)
	}
	if result.FindingsCount != 10 {
		t.Fatalf("resumed result findings = %d, want 10", result.FindingsCount)
	}
}

func TestRunInChunksRecordsProgressOnTheScan(t *testing.T) {
	engine := &chunkRecorder{}
	runner, job := newChunkRunner(t, engine, 5)
	_, err := runner.runInChunks(t.Context(), job, scanbase.ScanRequest{ProjectDir: job.CanonicalPath, ScannerID: engine.ID(), Paths: paths(10)})
	testutil.FailErr(t, "run in chunks", err)
	if job.Progress == nil || job.Progress.Chunks != 2 || job.Progress.Completed != 2 || job.Progress.Files != 10 {
		t.Fatalf("progress = %+v", job.Progress)
	}
	if _, err := os.Stat(filepath.Join(runner.DataDir)); err != nil {
		t.Fatalf("data dir: %v", err)
	}
}

func TestChunkPathsSplitsEvenly(t *testing.T) {
	if got := chunkPaths(paths(7), 3); len(got) != 3 || len(got[2]) != 1 {
		t.Fatalf("chunks = %v", got)
	}
	if got := chunkPaths(nil, 3); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("empty chunks = %v", got)
	}
}

func TestChunkResumeKeepsProjectPathsAcrossExecutionTrees(t *testing.T) {
	engine := &chunkRecorder{failOn: 2}
	runner, job := newChunkRunner(t, engine, 1)
	first := t.TempDir()
	_, err := runner.runInChunks(t.Context(), job, scanbase.ScanRequest{ProjectDir: first, Paths: []string{filepath.Join(first, "a.go"), filepath.Join(first, "b.go")}})
	if err == nil {
		t.Fatal("fixture did not interrupt after the first chunk")
	}
	engine.failOn = 0
	second := t.TempDir()
	got, err := runner.runInChunks(t.Context(), job, scanbase.ScanRequest{ProjectDir: second, Paths: []string{filepath.Join(second, "a.go"), filepath.Join(second, "b.go")}})
	testutil.FailErr(t, "resume with another execution tree", err)
	if len(got.Findings) != 2 || got.Findings[0].Locations[0].URI != "a.go" || got.Findings[1].Locations[0].URI != "b.go" {
		t.Fatalf("temporary paths survived resume: %+v", got)
	}
}

func TestChunkResumeRechecksInputsWhenBatchSizeChanges(t *testing.T) {
	engine := &chunkRecorder{failOn: 2}
	runner, job := newChunkRunner(t, engine, 4)
	req := scanbase.ScanRequest{ProjectDir: job.CanonicalPath, Paths: paths(10)}
	if _, err := runner.runInChunks(t.Context(), job, req); err == nil {
		t.Fatal("fixture did not interrupt after the first chunk")
	}
	engine.failOn, runner.ChunkFiles = 0, 3
	result, err := runner.runInChunks(t.Context(), job, req)
	testutil.FailErr(t, "resume with changed batching", err)
	if len(result.Findings) != len(req.Paths) || len(engine.batches) != 6 {
		t.Fatalf("reused a chunk with different inputs: findings=%d batches=%d", len(result.Findings), len(engine.batches))
	}
	for i, finding := range result.Findings {
		if finding.Locations[0].URI != req.Paths[i] {
			t.Fatalf("path %d duplicated or skipped: %s", i, finding.Locations[0].URI)
		}
	}
}

func TestReconcileSpillsCleansInterruptedChunkWriterAndPreservesActiveScan(t *testing.T) {
	ctx := t.Context()
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "chunks-reconcile.db"))
	dataDir := t.TempDir()
	projectDir := t.TempDir()

	interrupt := func(id string) string {
		t.Helper()
		engine := &chunkRecorder{failOn: 2}
		runner := NewRunner(store, &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{engine}}, nil, scancfg.DefaultRunnerConfig(), nil)
		runner.ChunkFiles = 4
		runner.DataDir = dataDir
		job := &api.CodeScan{
			ID:            id,
			CanonicalPath: projectDir,
			ScannerID:     engine.ID(),
			Categories:    engine.Categories(),
			ScanClaim:     api.ScanClaim{ClaimToken: "token-" + id},
			Status:        api.CodeScanStatusRunning,
		}
		testutil.FailErr(t, "insert "+id, store.Runs.Insert(ctx, *job, nil, ""))
		req := scanbase.ScanRequest{ProjectDir: projectDir, ScannerID: engine.ID(), Paths: paths(10)}
		if _, err := runner.runInChunks(ctx, job, req); err == nil || len(engine.batches) != 2 {
			t.Fatalf("%s did not stop on second chunk: batches=%d err=%v", id, len(engine.batches), err)
		}
		dir := runner.chunkDir(ctx, job)
		if _, err := os.Stat(chunkFile(dir, 0)); err != nil {
			t.Fatalf("%s did not retain its first chunk: %v", id, err)
		}
		return dir
	}

	// Active scans with the same execution identity are deduplicated. Release
	// the first record before starting the replacement in the same project.
	const orphanID = "scan-interrupted-orphan"
	orphanDir := interrupt(orphanID)
	_, err := store.DB().ExecContext(ctx, "DELETE FROM code_scans WHERE id = ?", orphanID)
	testutil.FailErr(t, "delete orphan scan record", err)
	got, err := store.Reads.Get(ctx, orphanID)
	testutil.FailErr(t, "verify orphan scan deleted", err)
	if got != nil {
		t.Fatalf("expected orphan scan record deleted, got %+v", got)
	}
	activeDir := interrupt("scan-interrupted-active")

	removed, err := scanbase.ReconcileSpills(ctx, dataDir, store)
	testutil.FailErr(t, "ReconcileSpills", err)
	if removed != 1 {
		t.Errorf("ReconcileSpills removed = %d, want 1", removed)
	}
	if _, err := os.Stat(filepath.Dir(orphanDir)); !os.IsNotExist(err) {
		t.Errorf("expected orphan scan spill dir removed, stat err = %v", err)
	}
	result, kept, err := loadChunk(activeDir, 0, chunkInputPaths(projectDir, paths(4)))
	testutil.FailErr(t, "read active scan chunk", err)
	if !kept || result == nil || result.FindingsCount != 4 {
		t.Errorf("expected active scan first chunk to remain reusable, got kept=%t result=%+v", kept, result)
	}
}
