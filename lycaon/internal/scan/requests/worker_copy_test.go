package toolapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	scan "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type branchScanner struct{ scantest.MockScanner }

func (*branchScanner) Run(_ context.Context, req scan.ScanRequest) (*output.Result, error) {
	if len(req.Paths) != 1 {
		return nil, fmt.Errorf("unexpected scan paths %v", req.Paths)
	}
	body, err := os.ReadFile(req.Paths[0])
	if err != nil {
		return nil, err
	}
	return &output.Result{FindingsCount: 1, Findings: []api.SecurityFinding{
		findingstest.Finding("r", api.FindingLevelHigh, string(body), "file.go", 1),
	}}, nil
}

func (*branchScanner) Ingest(_ context.Context, _ scan.ScanSource, result *output.Result, _ scan.IngestMeta) (evidence.Record, error) {
	return evidence.Record{Artifacts: map[string]any{
		"findings": result.Findings, "findings_count": len(result.Findings), "findings_stored": len(result.Findings),
	}}, nil
}

func TestWorkerScanRemainsPrivateAfterLanding(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "scans.db")
	testdbseed.InsertSession(t, db, "child", testdbseed.DefaultProjectID)
	store := scan.NewSQLStore(db)
	coord := newTestCoordinator(t, store, nil)
	root, err := scan.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "project root", err)
	worker := scanToolContext("child", root)
	worker.Identity.ProjectID = testdbseed.DefaultProjectID
	worker.Identity.ParentSessionID = "parent"
	worker.Identity.WorkerRecordID = "worker"
	worker.Identity.WorkerJobID = "job"
	worker.Source.Roots = append(worker.Source.Roots, projectroot.RootRef{ID: "r2", Label: "other", Path: t.TempDir()})
	for _, ref := range worker.Source.Roots {
		testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(ref.Path, "file.go"), []byte("project"), 0o600))
	}
	manager := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, layout, err := manager.CreateWorkerBranch(ctx, worker.Source.Roots, "r1", "job")
	testutil.FailErr(t, "create private branch", err)
	projectRoots := worker.Source.Roots
	worker.Source.Roots = layout.Roots
	worker.Source.WorkerBranchRoot = binding.Root
	worker.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	dirs, err := workspace.BranchRootRefs(binding.Root)
	testutil.FailErr(t, "branch folders", err)
	for _, dir := range dirs {
		testutil.FailErr(t, "write private change", os.WriteFile(filepath.Join(dir.Path, "file.go"), []byte("private "+dir.ID), 0o600))
	}
	engine := &branchScanner{}
	registry := &folderScanners{fanOutMockRegistry: fanOutMockRegistry{scanners: []scan.CodeScanner{engine}}}
	selected, err := registry.List()
	testutil.FailErr(t, "scanner selection", err)
	registry.selected = map[string][]scan.ScannerMeta{root: selected}
	coord.Registry = registry
	views := toolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: func(ctx context.Context, tc tools.ToolContext) (toolapi.CallerScope, error) {
		scope, err := attachedPackScope(ctx, tc)
		scope.ProjectID = tc.Identity.ProjectID
		for i := range scope.Folders {
			scope.Folders[i].Incarnation = "live"
			if tc.Identity.Agent == "restricted" {
				scope.Folders[i].Inventory.Restricted = true
				scope.Folders[i].Inventory.Readable = func(path string) bool { return path != "file.go" }
			}
		}
		return scope, err
	}}
	reg := tools.NewDefaultRegistry()
	full := cadence.New(store, coord, registry, nil, configuration.DefaultGatesConfig(), nil)
	testutil.FailErr(t, "register", toolapi.RegisterScanTools(reg, coord, views, registry, full, nil, nil, nil))
	var projectEvents atomic.Int64
	runner := execution.NewRunner(store, registry, engine, configuration.DefaultRunnerConfig(), nil)
	runner.Snapshots = coord.SnapshotStore()
	runner.OnTerminal = func(context.Context, api.CodeScan) { projectEvents.Add(1) }
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runner.Run(run)
	}()
	defer func() { cancel(); <-done }()
	restricted := worker
	restricted.Identity.Agent = "restricted"
	if _, err := reg.Run(ctx, "scan_pack", map[string]any{"paths": []any{"file.go"}}, restricted); err == nil {
		t.Fatal("worker started a scan on a withheld file")
	}
	if _, err := reg.Run(ctx, "scan_pack", map[string]any{}, restricted); err == nil {
		t.Fatal("implicit worker target scanned a withheld file")
	}
	if _, err := reg.Run(ctx, "scan_pack", map[string]any{"paths": []any{"@other/file.go"}}, worker); err == nil {
		t.Fatal("worker started a scan in its sibling folder")
	}
	scanBranch := func(args map[string]any) *api.CodeScan {
		t.Helper()
		args["completion"], args["timeout_ms"] = "summary", 5000
		raw, err := reg.Run(ctx, "scan_pack", args, worker)
		testutil.FailErr(t, "scan private source", err)
		var receipt toolapi.ScanPackToolResult
		testutil.FailErr(t, "receipt", json.Unmarshal([]byte(raw), &receipt))
		if receipt.Status != api.CodeScanStatusComplete || len(receipt.PerScan) != 1 || receipt.PerScan[0].RootID != "r1" {
			t.Fatalf("worker receipt = %+v", receipt)
		}
		rec, err := coord.Get(ctx, receipt.PerScan[0].ScanID)
		testutil.FailErr(t, "load private scan", err)
		workerSource, err := store.Reads.WorkerSource(ctx, rec.ID)
		testutil.FailErr(t, "load private scan worker source", err)
		if rec == nil || workerSource == nil || workerSource.WorkerID != "worker" || workerSource.JobID != worker.Identity.WorkerJobID ||
			workerSource.RootID != "r1" || rec.TargetKind != api.ScanTargetPaths || len(rec.Findings) != 1 || rec.Findings[0].Message != "private r1" {
			t.Fatalf("worker record = %+v workerSource = %+v", rec, workerSource)
		}
		return rec
	}
	first := scanBranch(map[string]any{})
	worker.Identity.WorkerJobID = "next"
	next := scanBranch(map[string]any{})
	if first.ID == next.ID {
		t.Fatal("another round reused the same private scan")
	}
	scanBranch(map[string]any{"paths": []any{"@root/file.go"}})
	for _, ref := range projectRoots {
		testutil.FailErr(t, "land change", os.WriteFile(filepath.Join(ref.Path, "file.go"), []byte("private "+ref.ID), 0o600))
	}
	testutil.FailErr(t, "retire branch", manager.DestroyWorkerWorkspace(ctx, binding))
	worker.Source.WorkerBranchRoot = ""
	worker.Source.BranchWorkspace = nil
	parent := scanToolContext("parent", root)
	parent.Identity.ProjectID = worker.Identity.ProjectID
	other := worker
	other.Identity.WorkerRecordID = "other"
	args := map[string]any{"scan_ids": []any{first.ID}, "view": "full"}
	for _, reader := range []tools.ToolContext{worker, parent} {
		raw, err := reg.Run(ctx, "scan_summary", args, reader)
		testutil.FailErr(t, "read private result", err)
		var record api.CodeScan
		testutil.FailErr(t, "decode result", json.Unmarshal([]byte(raw), &record))
		if record.CanonicalPath != "" || len(record.Findings) != 1 || record.Findings[0].Message != "private r1" {
			t.Fatalf("landed result = %+v", record)
		}
	}
	if _, err := reg.Run(ctx, "scan_summary", args, other); err == nil {
		t.Fatal("another worker read the private scan")
	}
	parent.Identity.Agent = "restricted"
	raw, err := reg.Run(ctx, "scan_summary", args, parent)
	testutil.FailErr(t, "restricted result", err)
	var hidden api.CodeScan
	testutil.FailErr(t, "decode restricted result", json.Unmarshal([]byte(raw), &hidden))
	if hidden.FindingsCount != 0 || len(hidden.Findings) > 0 || len(hidden.Result) > 0 {
		t.Fatalf("withheld file still visible: %+v", hidden)
	}
	var events int
	testutil.FailErr(t, "count ledger entries", db.QueryRowContext(ctx, "SELECT count(*) FROM scan_finding_events").Scan(&events))
	summary, err := coord.Summary(ctx, first.ID)
	testutil.FailErr(t, "project summary", err)
	if events != 0 || summary != nil || projectEvents.Load() != 0 {
		t.Fatalf("private scan reached the project: ledger=%d summary=%+v events=%d", events, summary, projectEvents.Load())
	}
}
