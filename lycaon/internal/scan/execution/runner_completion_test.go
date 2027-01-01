package execution

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

type completionOutbox struct{ committed func() }

func (*completionOutbox) EnqueueTx(context.Context, *sql.Tx, api.EventTopic, events.PublishKey, any) error {
	return nil
}

func (o *completionOutbox) Notify() { o.committed() }

// refusingOutbox fails the transaction that completes a scan while refuse is set.
type refusingOutbox struct{ refuse bool }

func (o refusingOutbox) EnqueueTx(_ context.Context, _ *sql.Tx, _ api.EventTopic, _ events.PublishKey, payload any) error {
	if event, ok := payload.(api.CodeScanEvent); ok && o.refuse && event.Status == api.CodeScanStatusComplete {
		return errors.New("event store is full")
	}
	return nil
}

func (refusingOutbox) Notify() {}

// A scan that fails while it completes leaves no index rows behind.
func TestOnlyCompletedScansAreIndexed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refuse  bool
		status  api.CodeScanStatus
		indexed int
	}{
		{name: "completed", status: api.CodeScanStatusComplete, indexed: 1},
		{name: "completion failed", refuse: true, status: api.CodeScanStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
			finding := findingstest.Finding("rule", api.FindingLevelHigh, "finding", "main.go", 1)
			scanner := &scantest.MockScanner{Result: &scanoutput.Result{FindingsCount: 1, Findings: []api.SecurityFinding{finding}}}
			runner := NewRunner(store, &scantest.MockRegistry{Scanner: scanner},
				&scanbase.IngesterImpl{Module: scancfg.DefaultModuleConfig()}, scancfg.DefaultRunnerConfig(), nil)
			runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
			root := t.TempDir()
			testdbseed.InsertProjectRoot(t, store.DB(), testdbseed.DefaultProjectID, root)
			writeScanSource(t, root, "main.go", "package main\n")
			testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), api.CodeScan{
				ID: "searched", CanonicalPath: root, ScannerID: scanner.ID(), Status: api.CodeScanStatusPending,
				Categories: scanner.Categories(), SourceSnapshotID: publishTestSnapshot(t, runner.Snapshots, root),
			}, nil, ""))
			job, err := store.Runs.ClaimNext(t.Context())
			testutil.FailErr(t, "claim scan", err)
			store.SetEventOutbox(refusingOutbox{refuse: tc.refuse})
			runner.execute(t.Context(), job)

			ended, err := store.Reads.Get(t.Context(), "searched")
			testutil.FailErr(t, "read ended scan", err)
			if ended.Status != tc.status {
				t.Fatalf("scan ended as %s: %s, want %s", ended.Status, ended.Error, tc.status)
			}
			var indexed int
			testutil.FailErr(t, "count indexed findings", store.DB().QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM evidence_index WHERE source_ref = 'searched'`).Scan(&indexed))
			if indexed != tc.indexed {
				t.Errorf("the index holds %d findings of the scan, want %d", indexed, tc.indexed)
			}
		})
	}
}

func TestRunnerCompletionSurvivesLeaseRetirementAfterCommit(t *testing.T) {
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
	finding := findingstest.Finding("new-rule", api.FindingLevelHigh, "new finding", "main.go", 1)
	scanner := &scantest.MockScanner{Result: &scanoutput.Result{FindingsCount: 1, Findings: []api.SecurityFinding{finding}}}
	ingester := &scanbase.IngesterImpl{Module: scancfg.DefaultModuleConfig()}
	runner := NewRunner(store, &scantest.MockRegistry{Scanner: scanner}, ingester, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
	root := t.TempDir()
	writeScanSource(t, root, "main.go", "package main\n")
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), api.CodeScan{
		ID: "complete-before-retirement", CanonicalPath: root, ScannerID: scanner.ID(),
		Status: api.CodeScanStatusPending, Categories: scanner.Categories(),
		SourceSnapshotID: publishTestSnapshot(t, runner.Snapshots, root),
	}, nil, ""))
	job, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.SetEventOutbox(&completionOutbox{committed: func() {
		committed, err := store.Reads.Get(t.Context(), job.ID)
		testutil.FailErr(t, "read committed transition", err)
		if committed != nil && committed.Status == api.CodeScanStatusComplete {
			cancel()
		}
	}})
	var terminal api.CodeScan
	runner.OnTerminal = func(ctx context.Context, scan api.CodeScan) {
		testutil.FailErr(t, "terminal context", ctx.Err())
		terminal = scan
	}
	runner.execute(ctx, job)
	if ctx.Err() == nil {
		t.Fatal("completion did not retire the execution context")
	}
	if terminal.Status != api.CodeScanStatusComplete || terminal.CompletedAt == nil || terminal.StartedAt == nil {
		t.Fatalf("terminal notification lost committed metadata: %+v", terminal)
	}
	open, err := store.Findings.OpenFindings(t.Context(), root, scanner.ID())
	testutil.FailErr(t, "read finding history", err)
	if len(open) != 1 {
		t.Fatalf("completion lost finding history: %+v", open)
	}
}
