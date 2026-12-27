package records_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// readSnapshotHookHandle pins each SQLite WAL read snapshot on BeginReadTx and
// fires onBeginRead after the snapshot is pinned, allowing a test to commit a
// concurrent write between snapshots without any global production callback.
type readSnapshotHookHandle struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *readSnapshotHookHandle) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := h.ReadHandle.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	var dummy int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM sqlite_master LIMIT 1").Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, err
	}
	if h.onBeginRead != nil {
		h.onBeginRead(int(h.calls.Add(1)))
	}
	return tx, nil
}

// TestPassAndScansReadFromOneSnapshot verifies through SQL that when the last
// scan of a running pass finishes concurrently during a read, both scan_status
// and scan_totals_for_pass observe either wholly before or wholly after, never
// a running pass paired with completed scan counts.
func TestPassAndScansReadFromOneSnapshot(t *testing.T) {
	const (
		rootPath  = "/repo/pass-snap"
		projectID = "proj-pass-snap"
		rootID    = "root-pass-snap"
		passID    = "pass-snap"
		scanID    = "scan-snap"
	)

	findings := []api.SecurityFinding{
		{
			RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
		},
		{
			RuleID: "r.two", Level: api.FindingLevelHigh, Message: "second",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-2"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}},
		},
	}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)

	setup := func(t *testing.T, name string) (*readSnapshotHookHandle, *recordrelations.Readers, *scanbase.SQLStore, *api.CodeScan) {
		t.Helper()
		ctx := t.Context()
		rawDB := testdbfixture.Open(t, "pass-snap-"+name+".db")
		hook := &readSnapshotHookHandle{ReadHandle: rawDB}
		sqlStore := scanbase.NewSQLStore(hook)
		coord := scanbase.NewCoordinator(sqlStore, nil, nil)
		t0 := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)

		rec := api.CodeScan{
			ID: scanID, AssessmentID: passID, CanonicalPath: rootPath,
			SourceSnapshotID: "snap-1", ScannerID: "opengrep",
			Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
			Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: "opengrep", Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: t0,
		}
		testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim scan", err)
		if claimed == nil || claimed.ID != scanID {
			t.Fatalf("claimed = %+v, want %s", claimed, scanID)
		}

		reqRoots := []scanbase.RequiredRoot{{
			RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
			Scanners: []string{"opengrep"},
		}}
		testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
			ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep"},
			Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
		}))
		testutil.FailErr(t, "bind scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))

		prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scanrecords.RootScope{
			ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
			CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
		}, "sess-snap")
		prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
			ProjectID: projectID, SessionID: "sess-snap", Authorized: true,
			Folders: []scanfindings.InventoryScope{{RootPath: rootPath}},
		}))
		return hook, readers, sqlStore, claimed
	}

	t.Run("scan_status", func(t *testing.T) {
		hook, readers, sqlStore, claimed := setup(t, "status")
		var once sync.Once
		var finErr error
		hook.onBeginRead = func(call int) {
			if call != 1 {
				return
			}
			once.Do(func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, res, err := recordtest.Query(t.Context(), readers, true,
			"SELECT state, COALESCE(CAST(open_count AS TEXT), '<NULL>') FROM scan_status WHERE pass_id = 'pass-snap' AND severity = 'high'")
		testutil.FailErr(t, "scan_status query", err)
		testutil.FailErr(t, "concurrent finalize", finErr)

		// Must be wholly before (running + NULL + settling) or wholly after (settled + 2).
		switch out {
		case "running|<NULL>":
			if !hasGapReason(res.Coverage, recordrelations.ReasonSettling) {
				t.Errorf("scan_status running row missing settling gap: coverage=%+v", res.Coverage)
			}
		case "settled|2":
		default:
			t.Errorf("scan_status mixed snapshot: got %q coverage=%+v, want wholly before (running|<NULL> + settling) or wholly after (settled|2)", out, res.Coverage)
		}
	})

	t.Run("scan_totals_for_pass", func(t *testing.T) {
		hook, readers, sqlStore, claimed := setup(t, "totals")
		var once sync.Once
		var finErr error
		hook.onBeginRead = func(call int) {
			if call != 1 {
				return
			}
			once.Do(func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, res, err := recordtest.Query(t.Context(), readers, false,
			"SELECT state, finding_count, scope_complete FROM scan_totals_for_pass('pass-snap')")
		testutil.FailErr(t, "scan_totals_for_pass query", err)
		testutil.FailErr(t, "concurrent finalize", finErr)

		// Must be wholly before (running|0|0 + settling) or wholly after (complete|2|...).
		switch out {
		case "running|0|0":
			if !hasGapReason(res.Coverage, recordrelations.ReasonSettling) {
				t.Errorf("scan_totals_for_pass running row missing settling gap: coverage=%+v", res.Coverage)
			}
		case "complete|2|0", "complete|2|1":
		default:
			t.Errorf("scan_totals_for_pass mixed snapshot: got %q coverage=%+v, want wholly before (running|0|0 + settling) or wholly after", out, res.Coverage)
		}
		if hook.calls.Load() != 1 {
			t.Errorf("scan_totals_for_pass opened %d read snapshots, want 1", hook.calls.Load())
		}
	})
}
