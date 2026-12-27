package cadence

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
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type proofSnapshotHook struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *proofSnapshotHook) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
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

// TestRecordProofsForPassPathUsesOneSnapshot verifies that recordProofsForPassPath
// reads scans and path obligations from one snapshot so a concurrent scan bind
// clearing the obligation cannot publish a proof missing the new scan.
func TestRecordProofsForPassPathUsesOneSnapshot(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "cadence-proof-snap.db")
	hook := &proofSnapshotHook{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	const (
		rootPath  = "/repo/proof-snap"
		projectID = "proj-proof-snap"
		rootID    = "root-proof-snap"
		passID    = "pass-proof-snap"
	)
	t0 := time.Date(2026, 4, 2, 15, 0, 0, 0, time.UTC)

	makeScan := func(id, scanner string, at time.Time) api.CodeScan {
		return api.CodeScan{
			ID: id, AssessmentID: passID, CanonicalPath: rootPath,
			SourceSnapshotID: "snap-" + id, ScannerID: scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
			Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: at,
		}
	}
	rawRes, err := json.Marshal(map[string]any{"findings": []api.SecurityFinding{}})
	testutil.FailErr(t, "marshal", err)

	// Seed opengrep complete and gitleaks owed (not yet bound).
	testutil.FailErr(t, "insert og", sqlStore.Runs.Insert(ctx, makeScan("scan-og", "opengrep", t0), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim og", err)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, rawRes, nil, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize og", err)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep", "gitleaks"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind og", sqlStore.FullPasses.BindFullPassScan(ctx, passID, "scan-og"))
	testutil.FailErr(t, "set gitleaks owed", sqlStore.Series.UpsertSeries(ctx, scanbase.SeriesRow{
		CanonicalPath: rootPath, ScannerID: "gitleaks",
		PendingPassID: passID, PendingPassAt: t0,
	}))

	svc := &Service{fullPasses: sqlStore.FullPasses}

	// On the first snapshot read, concurrently bind gitleaks's pending scan and
	// clear its obligation. With a single snapshot, recordProofsForPassPath still
	// sees gitleaks owed and must NOT publish a premature proof missing gitleaks.
	var once sync.Once
	var bindErr, clearErr error
	hook.onBeginRead = func(call int) {
		if call != 1 {
			return
		}
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if err := sqlStore.Runs.Insert(context.Background(), makeScan("scan-gl", "gitleaks", t0.Add(time.Second)), nil, ""); err != nil {
					bindErr = err
					return
				}
				bindErr = sqlStore.FullPasses.BindFullPassScan(context.Background(), passID, "scan-gl")
				clearErr = sqlStore.Series.UpsertSeries(context.Background(), scanbase.SeriesRow{
					CanonicalPath: rootPath, ScannerID: "gitleaks",
				})
			}()
			<-done
		})
	}

	testutil.FailErr(t, "recordProofsForPassPath", svc.recordProofsForPassPath(ctx, passID, rootPath, "", false))
	testutil.FailErr(t, "concurrent bind", bindErr)
	testutil.FailErr(t, "concurrent clear", clearErr)

	proofs, err := sqlStore.FullPasses.ListPassRootProofs(ctx, passID)
	testutil.FailErr(t, "list proofs", err)
	if len(proofs) != 0 {
		t.Fatalf("published premature proof while gitleaks was owed in snapshot: %+v", proofs)
	}
	if hook.calls.Load() != 1 {
		t.Errorf("recordProofsForPassPath opened %d read snapshots, want 1", hook.calls.Load())
	}
}
