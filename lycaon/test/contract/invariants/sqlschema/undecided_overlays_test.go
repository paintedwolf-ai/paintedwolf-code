package sqlschema

import (
	"strings"
	"testing"
)

func TestFindSQLCompletePendingJoin(t *testing.T) {
	t.Parallel()
	failing := []string{
		`SELECT id FROM worker_jobs WHERE status = 'complete' AND merge_status = 'pending'`,
		`CREATE INDEX idx ON worker_jobs(id) WHERE status = 'complete' AND merge_status IN ('pending', 'applying')`,
		`SELECT wj.id FROM worker_jobs wj WHERE wj.project_id = ? AND wj.status IN ('complete') AND wj.merge_status = 'pending'`,
	}
	for _, sql := range failing {
		if findSQLCompletePendingJoinOffset(sql) < 0 {
			t.Errorf("expected failing SQL to be caught: %s", sql)
		}
	}
	multiBranch := "SELECT id FROM worker_jobs WHERE status = 'complete'\n" +
		"UNION ALL\n" +
		"SELECT id FROM worker_jobs WHERE merge_status = 'pending'\n" +
		"   OR status = 'complete' AND merge_status = 'pending'\n"
	got := findSQLCompletePendingJoinOffset(multiBranch)
	want := strings.LastIndex(multiBranch, " status = 'complete'")
	if got != want {
		t.Errorf("multi-branch offset = %d (line %d), want %d (line %d)",
			got, 1+strings.Count(multiBranch[:max(got, 0)], "\n"),
			want, 1+strings.Count(multiBranch[:want], "\n"))
	}
	passing := []string{
		`SELECT id FROM undecided_worker_overlays ORDER BY created_at, id`,
		`SELECT id FROM worker_jobs WHERE merge_status = 'pending'`,
		`SELECT id FROM worker_jobs WHERE status = 'complete' OR merge_status = 'pending'`,
		`SELECT id FROM worker_jobs WHERE status = 'complete' UNION SELECT id FROM worker_jobs WHERE merge_status = 'pending'`,
	}
	for _, sql := range passing {
		if off := findSQLCompletePendingJoinOffset(sql); off >= 0 {
			t.Errorf("expected passing SQL to be accepted, got offset %d: %s", off, sql)
		}
	}
}
