package scan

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
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type snapshotTestHandle struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *snapshotTestHandle) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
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

func assertScanSnapshotConsistent(t *testing.T, label string, got api.CodeScan) {
	t.Helper()
	switch got.Status {
	case api.CodeScanStatusRunning:
		if got.CompletedAt != nil {
			t.Errorf("%s: running scan has CompletedAt=%v", label, got.CompletedAt)
		}
		if got.CoverageStatus.IsEstablishesAbsence() || got.FindingSetID != "" || (got.FindingsStored != nil && *got.FindingsStored > 0) || len(got.Findings) > 0 {
			t.Errorf("%s: mixed running row with complete facts: coverage=%q findingSet=%q stored=%v findings=%d",
				label, got.CoverageStatus, got.FindingSetID, got.FindingsStored, len(got.Findings))
		}
	case api.CodeScanStatusComplete:
		if got.CompletedAt == nil {
			t.Errorf("%s: complete scan missing CompletedAt", label)
		}
		if !got.CoverageStatus.IsEstablishesAbsence() || got.FindingSetID == "" || got.FindingsStored == nil || *got.FindingsStored != 2 {
			t.Errorf("%s: incomplete complete row: coverage=%q findingSet=%q stored=%v",
				label, got.CoverageStatus, got.FindingSetID, got.FindingsStored)
		}
	default:
		t.Errorf("%s: unexpected status %q", label, got.Status)
	}
}

func TestScanReadSnapshotNeverMixesRunningAndComplete(t *testing.T) {
	cases := []struct {
		name string
		read func(ctx context.Context, s *SQLStore, passID, scanID, canonicalPath string) (api.CodeScan, error)
	}{
		{
			name: "ListScopedScans",
			read: func(ctx context.Context, s *SQLStore, _, scanID, canonicalPath string) (api.CodeScan, error) {
				scans, _, err := s.FullPasses.ListScopedScans(ctx, "proj-snap", "root-snap", "inc-1", canonicalPath, 10, false)
				if err != nil {
					return api.CodeScan{}, err
				}
				for _, sc := range scans {
					if sc.ID == scanID {
						return sc, nil
					}
				}
				return api.CodeScan{}, nil
			},
		},
		{
			name: "PassScans",
			read: func(ctx context.Context, s *SQLStore, passID, scanID, _ string) (api.CodeScan, error) {
				scans, err := s.FullPasses.PassScans(ctx, passID)
				if err != nil {
					return api.CodeScan{}, err
				}
				for _, sc := range scans {
					if sc.ID == scanID {
						return sc, nil
					}
				}
				return api.CodeScan{}, nil
			},
		},
		{
			name: "ReadStore.Get",
			read: func(ctx context.Context, s *SQLStore, _, scanID, _ string) (api.CodeScan, error) {
				sc, err := s.Reads.Get(ctx, scanID)
				if err != nil || sc == nil {
					return api.CodeScan{}, err
				}
				return *sc, nil
			},
		},
	}

	findings := []api.SecurityFinding{
		{
			RuleID: "r1", Level: api.FindingLevelHigh, Message: "f1",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
		},
		{
			RuleID: "r2", Level: api.FindingLevelMedium, Message: "f2",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-2"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}},
		},
	}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rawDB := testdbfixture.Open(t, "scan-snapshot-"+tc.name+".db")
			hook := &snapshotTestHandle{ReadHandle: rawDB}
			sqlStore := NewSQLStore(hook)
			canonicalPath := "/repo/snap"
			passID := "pass-snap"
			scanID := "scan-snap"
			t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

			rec := api.CodeScan{
				ID: scanID, AssessmentID: passID, CanonicalPath: canonicalPath,
				SourceSnapshotID: "snap-1", ScannerID: "opengrep",
				Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
				Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
				ScanExecutionEvidence: api.ScanExecutionEvidence{
					ExecutionManifest: &api.ScanExecutionManifest{
						SchemaVersion: "v1", ScannerID: "opengrep", Engine: "test", Driver: "test",
						ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
						FingerprintScheme: api.ScanFingerprintScheme,
					},
					ExecutionFingerprint: strings.Repeat("b", 64),
					FingerprintScheme:    api.ScanFingerprintScheme,
					SourceCaptureQuality: "exact",
					SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
				},
				CreatedAt: t0,
			}
			testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, rec, nil, ""))
			claimed, err := sqlStore.Runs.ClaimNext(ctx)
			testutil.FailErr(t, "claim scan", err)
			if claimed == nil || claimed.ID != scanID {
				t.Fatalf("claimed = %+v, want %s", claimed, scanID)
			}

			reqRoots := []RequiredRoot{{
				RootID: "root-snap", Incarnation: "inc-1", ProjectID: "proj-snap", CanonicalPath: canonicalPath,
			}}
			testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, FullPassDraft{
				ID: passID, CanonicalPath: canonicalPath, Scanners: []string{"opengrep"},
				Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
			}))
			testutil.FailErr(t, "bind scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))

			var once sync.Once
			var hookFired atomic.Bool
			var finWon bool
			var finErr error
			hook.onBeginRead = func(call int) {
				if call != 1 {
					return
				}
				once.Do(func() {
					hookFired.Store(true)
					done := make(chan struct{})
					go func() {
						defer close(done)
						finWon, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
					}()
					<-done
				})
			}

			got, err := tc.read(ctx, sqlStore, passID, scanID, canonicalPath)
			testutil.FailErr(t, tc.name, err)
			testutil.FailErr(t, "concurrent finalize", finErr)
			if !hookFired.Load() {
				t.Fatalf("%s: snapshot read hook never fired", tc.name)
			}
			if !finWon {
				t.Fatalf("%s: concurrent finalize lost (won=false)", tc.name)
			}
			if got.ID != scanID {
				t.Fatalf("%s did not return %s", tc.name, scanID)
			}
			if got.Status != api.CodeScanStatusRunning {
				t.Fatalf("%s: pinned snapshot status = %q, want %q", tc.name, got.Status, api.CodeScanStatusRunning)
			}
			assertScanSnapshotConsistent(t, tc.name, got)
			after, err := sqlStore.Reads.Get(ctx, scanID)
			testutil.FailErr(t, "read finalized scan after snapshot", err)
			if after == nil || after.Status != api.CodeScanStatusComplete {
				t.Fatalf("%s: finalized scan status = %+v, want complete", tc.name, after)
			}
		})
	}
}
