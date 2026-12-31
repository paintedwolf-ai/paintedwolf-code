package records_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// detailReaders reads scan_details from a database in which sess-1 asked for
// the scans. A complete scan has a finding set unless its detail was pruned.
func detailReaders(t *testing.T, scans []api.CodeScan) *recordrelations.Readers {
	t.Helper()
	store := testdbfixture.Open(t, "scan_details.db")
	testdbseed.InsertSession(t, store, "sess-1", testdbseed.DefaultProjectID)
	const at = "2026-12-22T00:00:00Z"
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := store.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, "seed scan details", err)
	}
	for _, scan := range scans {
		exec(`INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key) VALUES (?, ?, '["security"]', ?, ?, ?)`,
			scan.ID, scan.CanonicalPath, string(scan.Status), at, scan.ID)
		exec(`INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('sess-1', ?, ?)`, scan.ID, at)
		if scan.Status != api.CodeScanStatusComplete {
			continue
		}
		set := "set-" + scan.ID
		exec(`INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, target_kind, trigger, created_at)
			VALUES (?, ?, 'snap', '[]', 'full', 'manual', ?)`, scan.AssessmentID, scan.CanonicalPath, at)
		exec(`INSERT INTO scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json, execution_fingerprint, fingerprint_scheme, finding_set_id)
			VALUES (?, ?, 'full', '{}', 'fp', 'v1', ?)`, scan.ID, scan.AssessmentID, set)
		if scan.DetailPrunedAt != "" {
			continue
		}
		exec(`INSERT INTO scan_finding_sets (id, scan_id, canonical_path, scanner_id, source_snapshot_id, execution_fingerprint, fingerprint_scheme, coverage_status, created_at)
			VALUES (?, ?, ?, ?, 'snap', 'fp', 'v1', 'complete', ?)`, set, scan.ID, scan.CanonicalPath, scan.ScannerID, at)
		for i, finding := range scan.Findings {
			raw, err := json.Marshal(finding)
			testutil.FailErr(t, "encode finding", err)
			exec(`INSERT INTO scan_finding_entries (finding_set_id, ordinal, finding_json) VALUES (?, ?, ?)`, set, i, string(raw))
		}
	}
	readers := &recordrelations.Readers{}
	questionrelations.BindReaders(readers, func(ctx context.Context, read func(questionrelations.ReaderContext) error) error {
		tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		return read(questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
			Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
			Topology: recordrelations.Topology{SessionID: "sess-1"},
		}})
	})
	return readers
}
