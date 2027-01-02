package db

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestListFullPassMemberObligationsReportsDamagedScannerLists(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()

	_, err := store.ExecContext(ctx, `
		INSERT INTO scan_series (canonical_path, scanner_id, categories_json, updated_at, owes_from_order)
		VALUES ('/proj/d', 's1', '[]', '2026-12-01T00:00:00Z', 1)`)
	testutil.FailErr(t, "seed scan series", err)

	for _, seed := range []struct {
		id, path, scanners, roots string
		wantCorrupt               bool
	}{
		{"pass-bad-top", "/proj/a", `[1]`, `[]`, true},
		{"pass-empty-top", "/proj/b", `[""]`, `[]`, true},
		{"pass-bad-root", "/proj/c", `["s1"]`, `[{"root_id":"r1","canonical_path":"/proj/c","scanners":[1]}]`, true},
		{"pass-valid", "/proj/d", `["s1"]`, `[]`, false},
	} {
		_, err := store.ExecContext(ctx, `
			INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, required_roots_json, start_order)
			VALUES (?, ?, ?, 'manual', '2026-12-01T00:00:00Z', ?, 1)`,
			seed.id, seed.path, seed.scanners, seed.roots)
		testutil.FailErr(t, "seed "+seed.id, err)

		rows, err := New(store).ListFullPassMemberObligations(ctx, ListFullPassMemberObligationsParams{PassID: seed.id})
		testutil.FailErr(t, "list obligations "+seed.id, err)
		if seed.wantCorrupt {
			if len(rows) != 1 || rows[0].ObligationState != "corrupt" {
				t.Errorf("%s rows = %+v, want single corrupt row", seed.id, rows)
			}
		} else if len(rows) != 1 || rows[0].ObligationState == "corrupt" || rows[0].ScannerID != "s1" {
			t.Errorf("%s rows = %+v, want single non-corrupt row for s1", seed.id, rows)
		}
	}
}
