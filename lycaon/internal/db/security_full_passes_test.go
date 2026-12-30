package db

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestListFullPassMemberObligationsReportsDamagedScannerLists(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()

	for _, seed := range []struct {
		id, path, scanners, roots string
	}{
		{"pass-bad-top", "/proj/a", `[1]`, `[]`},
		{"pass-empty-top", "/proj/b", `[""]`, `[]`},
		{"pass-bad-root", "/proj/c", `["s1"]`, `[{"root_id":"r1","canonical_path":"/proj/c","scanners":[1]}]`},
		{"pass-valid", "/proj/d", `["s1"]`, `[]`},
	} {
		_, err := store.ExecContext(ctx, `
			INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, required_roots_json, start_order)
			VALUES (?, ?, ?, 'manual', '2026-12-01T00:00:00Z', ?, 1)`,
			seed.id, seed.path, seed.scanners, seed.roots)
		testutil.FailErr(t, "seed "+seed.id, err)
	}

	rows, err := New(store).ListFullPassMemberObligations(ctx, ListFullPassMemberObligationsParams{})
	testutil.FailErr(t, "list obligations", err)

	byPass := map[string][]string{}
	for _, r := range rows {
		byPass[r.PassID] = append(byPass[r.PassID], r.ObligationState)
	}
	for _, id := range []string{"pass-bad-top", "pass-empty-top", "pass-bad-root"} {
		states := byPass[id]
		if len(states) != 1 || states[0] != "corrupt" {
			t.Errorf("%s states = %v, want [corrupt]", id, states)
		}
	}
	if len(byPass["pass-valid"]) != 1 || byPass["pass-valid"][0] == "corrupt" {
		t.Errorf("pass-valid states = %v, want single non-corrupt target", byPass["pass-valid"])
	}
}
