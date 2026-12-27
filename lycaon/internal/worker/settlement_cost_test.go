package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Compare two independently prepared workers after an identical source observation.
// Only the second worker checks for evidence to compare at completion.
func TestWorkerSettlementSurveyCost(t *testing.T) {
	var before, after time.Duration
	t.Run("before", func(t *testing.T) { before = measureWorkerSettlement(t, false) })
	t.Run("after", func(t *testing.T) { after = measureWorkerSettlement(t, true) })
	if before > 0 && after > 0 {
		t.Logf("settlement_pair os=%s arch=%s before=%s after=%s delta=%s ratio=%.3f", runtime.GOOS, runtime.GOARCH, before, after, after-before, float64(after)/float64(before))
	}
}

func measureWorkerSettlement(t *testing.T, lookup bool) time.Duration {
	const files = 20_000
	const size = 4096
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	for i := range files {
		dir := filepath.Join(source, fmt.Sprintf("part%03d", i/100))
		if i%100 == 0 {
			testutil.FailErr(t, "create package", os.Mkdir(dir, 0o755))
		}
		prefix := fmt.Sprintf("package bench\n// %05d ", i)
		body := prefix + strings.Repeat("x", size-len(prefix)-1) + "\n"
		testutil.FailErr(t, "write source file", os.WriteFile(filepath.Join(dir, fmt.Sprintf("file%05d.go", i)), []byte(body), 0o644))
	}
	f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
	gittest.Init(t, source)
	gittest.Run(t, source, "add", "-A")
	gittest.CommitAt(t, source, "seed tree", time.Unix(1700000000, 0).UTC())
	f.manager.WithRecovery(openFixtureRecovery(t, f.branches))
	ledger := sourceledger.New(f.db, filepath.Join(testbaseline.DataDir(t, f.db), "source-content"), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close observations", ledger.Snapshots.Close()) })
	f.queue.Branches.SetBaselineStore(ledger.Baselines)
	verify := verification.New(nil, nil, nil, nil)
	verify.SetSourceObservations(ledger.Inventory)
	task := f.claimForDelivery(t, store.NewSQL(f.db))
	root := task.WorkspaceRoot
	_, facts, _, ok := workspace.LookupBranchPreparedView(root)
	if !ok || facts.PreparationKind != adapter.PreparationMaterialized {
		t.Fatalf("expected a materialized branch: %+v", facts)
	}
	repochangetest.Watch(t, root)
	testutil.FailErr(t, "edit one file", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))
	warmStart := time.Now()
	rev, digest := verify.SettledRevision(t.Context(), root)
	warmElapsed := time.Since(warmStart)
	initial := ledger.Snapshots.Metrics()
	coverage := repochange.Coverage(root)
	t.Logf("prior_observation lookup=%t files=%d bytes=%d elapsed=%s exact=%t watching=%t complete=%t metrics=%+v", lookup, files, files*size, warmElapsed, rev != "" && digest != "", coverage.Watching, coverage.Complete, initial)
	if rev == "" || digest == "" || !coverage.Watching || initial.StatChecks < files {
		t.Error("prior observation did not establish an exact, watched large tree")
	}

	var calls int
	var lookupTime time.Duration
	if lookup {
		repos := store.NewSQL(f.db)
		checks := verification.New(repos.Sessions, repos.Transcript, nil, transcript.New(repos.Sessions, repos.Transcript, nil, nil, nil))
		checks.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
		checks.SetDataDir(t.TempDir())
		f.queue.Branches.SetSettledChecks(checks.SettledWorkerChecks)
		checks.SetRevisionSource(func(ctx context.Context, path string) (string, string) {
			calls++
			start := time.Now()
			revision, identity := verify.SettledRevision(ctx, path)
			lookupTime += time.Since(start)
			return revision, identity
		})
	}
	var events []sourcesnapshot.SurveyEvent
	unsubscribe := ledger.Snapshots.ObserveSurveys(func(ev sourcesnapshot.SurveyEvent) {
		events = append(events, ev)
	})
	defer unsubscribe()
	ctx, cancel := terminalOutcomeContext(t.Context())
	defer cancel()
	result := api.WorkerResult{Status: "complete", Summary: "Updated main.go", ReportEvaluated: true}
	start := time.Now()
	won, err := f.queue.Complete(ctx, task, result)
	elapsed := time.Since(start)
	final := ledger.Snapshots.Metrics()
	surveys := final.Surveys - initial.Surveys
	confirms := final.ConfirmRuns - initial.ConfirmRuns
	t.Logf("settlement lookup=%t total=%s revision_calls=%d revision_time=%s other=%s physical_walks=%d surveys=%d confirmations=%d content_reads=%d stat_checks=%d stat_reuses=%d",
		lookup, elapsed, calls, lookupTime, elapsed-lookupTime, surveys+confirms, surveys, confirms,
		final.ContentReads-initial.ContentReads, final.StatChecks-initial.StatChecks, final.StatReuses-initial.StatReuses)
	for _, ev := range events {
		t.Logf("settlement_walk lookup=%t phase=%s reason=%s verify=%v", lookup, ev.Phase, ev.Reason, ev.Verify)
	}
	testutil.FailErr(t, "complete worker", err)
	done, ok := f.queue.reads.Get(task.ID)
	if !won || !ok || done.Status != api.WorkerStatusComplete || done.MergeStatus != api.WorkerMergeStatusPending || done.Result == nil || done.Result.ChangeReport == nil {
		t.Fatalf("worker did not settle: won=%t task=%+v", won, done)
	}
	report := done.Result.ChangeReport
	if report.WorkspaceDirty || !slices.Equal(report.ChangedPaths, []string{"main.go"}) || report.Changed == nil || report.Changed.Files != 1 {
		t.Fatalf("unexpected saved changes: %+v", report)
	}
	if calls != 0 || surveys != 0 || confirms != 0 || report.SourceRevision != "" || report.SourceRootDigest != "" {
		t.Fatalf("unnecessary lookup or identity without checks: calls=%d", calls)
	}
	return elapsed
}
