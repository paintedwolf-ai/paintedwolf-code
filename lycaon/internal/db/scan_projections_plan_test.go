package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBoardAssessmentCandidatesUsesCanonicalPathIndex(t *testing.T) {
	database, err := Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "board_candidates",
			sql:  "EXPLAIN QUERY PLAN " + boardAssessmentCandidates,
			args: []any{`["/repo/a"]`, "/repo/a"},
		},
		{
			name: "comparison_candidates",
			sql:  "EXPLAIN QUERY PLAN " + comparisonAssessmentCandidates,
			args: []any{"/repo/a"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := database.QueryContext(t.Context(), tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN %s: %v", tc.name, err)
			}
			defer func() { _ = rows.Close() }()

			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan plan row: %v", err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("plan rows err: %v", err)
			}
			plan := strings.Join(details, "\n")
			t.Logf("%s query plan:\n%s", tc.name, plan)
			if strings.Contains(plan, "SCAN a") || strings.Contains(plan, "SCAN b") || strings.Contains(plan, "SCAN security_assessments") {
				t.Fatalf("%s performed a full table scan on security_assessments:\n%s", tc.name, plan)
			}
			if !strings.Contains(plan, "idx_security_assessments_path_created (canonical_path=?)") ||
				!strings.Contains(plan, "idx_security_assessments_complete (canonical_path=?)") {
				t.Fatalf("%s did not search both canonical_path indexes:\n%s", tc.name, plan)
			}
		})
	}
}
