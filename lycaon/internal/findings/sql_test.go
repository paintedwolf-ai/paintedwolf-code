package findings_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newFindingsStore(t *testing.T, sessionIDs ...string) *findings.SQLStore {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	for _, sessionID := range sessionIDs {
		testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	}
	return findings.NewSQLStore(sqlDB)
}

func appendFinding(t *testing.T, store *findings.SQLStore, sessionID, agent, summary, ref string) bool {
	t.Helper()
	appended, err := store.Append(context.Background(), sessionID, agent, summary, ref, "")
	testutil.FailErr(t, "append finding", err)
	return appended
}

func listFindings(t *testing.T, store *findings.SQLStore, sessionID string, max int) []findings.Finding {
	t.Helper()
	rows, err := store.List(context.Background(), sessionID, max)
	testutil.FailErr(t, "list findings", err)
	return rows
}

func recentFindings(t *testing.T, store *findings.SQLStore, sessionID, exclude string, afterID int64, max int, since time.Time) ([]findings.Finding, int64) {
	t.Helper()
	rows, next, err := store.Recent(context.Background(), sessionID, exclude, afterID, max, since)
	testutil.FailErr(t, "recent findings", err)
	return rows, next
}

func TestSQLStore_AppendAndList(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	pd := "/proj"
	appendFinding(t, store, pd, "job-a", "found the score class", "score.py")
	appendFinding(t, store, pd, "job-b", "wired the sound manager", "sound.py")

	got := listFindings(t, store, pd, 10)
	if len(got) != 2 {
		t.Fatalf("list = %d want 2", len(got))
	}
	if got[1].Agent != "job-b" || got[1].Summary != "wired the sound manager" {
		t.Fatalf("newest = %+v", got[1])
	}
	if got[0].Ref != "score.py" {
		t.Fatalf("oldest ref = %q want score.py", got[0].Ref)
	}
}

func TestSQLStoreRetainsFindingsForPaging(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	for i := range 205 {
		appendFinding(t, store, "/proj", "job", fmt.Sprintf("finding-%03d", i), "")
	}

	got := listFindings(t, store, "/proj", 500)
	if len(got) != 205 || got[0].Summary != "finding-000" {
		t.Fatalf("retained findings = %d first = %q", len(got), got[0].Summary)
	}
}

func TestSQLStore_RecentCursorExcludesAuthor(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	pd := "/proj"
	appendFinding(t, store, pd, "job-a", "a1", "")
	appendFinding(t, store, pd, "job-b", "b1", "")

	notes, cursor := recentFindings(t, store, pd, "job-a", 0, 10, time.Time{})
	if len(notes) != 1 || notes[0].Agent != "job-b" {
		t.Fatalf("recent excluding job-a = %+v", notes)
	}
	if cursor != 2 {
		t.Fatalf("cursor = %d want 2", cursor)
	}
	more, nextCursor := recentFindings(t, store, pd, "job-a", cursor, 10, time.Time{})
	if len(more) != 0 || nextCursor != 2 {
		t.Fatalf("recent after cursor = %+v cursor=%d", more, nextCursor)
	}
}

func TestSQLStore_RecentSinceSpawn(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "since.db")
	store := findings.NewSQLStore(sqlDB)
	pd := "/proj"
	testdbseed.InsertSession(t, sqlDB, pd, testdbseed.DefaultProjectID)
	oldTime := time.Now().UTC().Add(-time.Hour)
	_, err := sqlDB.ExecContext(t.Context(),
		`INSERT INTO findings (session_id, agent, summary, ref, created_at) VALUES (?, ?, ?, ?, ?)`,
		pd, "old-job", "prior run", "", oldTime.Format(time.RFC3339),
	)
	testutil.FailErr(t, "insert old finding", err)
	appendFinding(t, store, pd, "job-new", "after spawn", "")

	spawnAt := time.Now().UTC().Add(-time.Minute)
	notes, _ := recentFindings(t, store, pd, "", 0, 10, spawnAt)
	if len(notes) != 1 || notes[0].Agent != "job-new" {
		t.Fatalf("since-spawn recent = %+v", notes)
	}
	if got := listFindings(t, store, pd, 10); len(got) != 2 {
		t.Fatalf("worklog list = %d want 2 (since filter must not affect List)", len(got))
	}
}

func TestSQLStore_ScopedByProject(t *testing.T) {
	store := newFindingsStore(t, "/proj-a", "/proj-b")
	appendFinding(t, store, "/proj-a", "job", "note a", "")
	appendFinding(t, store, "/proj-b", "job", "note b", "")
	if got := listFindings(t, store, "/proj-a", 10); len(got) != 1 || got[0].Summary != "note a" {
		t.Fatalf("proj-a findings = %+v", got)
	}
}

func TestSQLStore_AppendIdempotent(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	const session = "/proj"
	if !appendFinding(t, store, session, "job-a", "peer note", "src/main.go") {
		t.Fatal("first append should insert")
	}
	if appendFinding(t, store, session, "job-a", "peer note", "src/main.go") {
		t.Fatal("duplicate append should be idempotent")
	}
	if got := listFindings(t, store, session, 10); len(got) != 1 {
		t.Fatalf("list = %d want 1", len(got))
	}
}

func TestSQLDeliverySurvivesStoreRecreationAndResponseReplay(t *testing.T) {
	database := testdbfixture.Open(t, "delivery.db")
	testdbseed.InsertSession(t, database, "root", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs(id,project_id,parent_session_id,agent_type,status,prompt,brief,created_at) VALUES ('worker',?,'root','implementer','running','fixture','fixture',?)`, testdbseed.DefaultProjectID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed worker", err)
	store := findings.NewSQLStore(database)
	delivered := findings.Delivery{Cursor: 11, Notes: []findings.Finding{{ID: 11, Summary: "retained contract", Ref: "source.go", HasBody: true}}}
	testutil.FailErr(t, "commit delivery", store.CommitDelivery(t.Context(), "worker", "response", delivered))
	testutil.FailErr(t, "replay receipt", store.CommitDelivery(t.Context(), "worker", "response", findings.Delivery{Cursor: 99}))
	testutil.FailErr(t, "late older response", store.CommitDelivery(t.Context(), "worker", "older-response", findings.Delivery{Cursor: 4}))
	var count int
	testutil.FailErr(t, "count delivery state", database.QueryRowContext(t.Context(), `SELECT count(*) FROM worker_finding_delivery`).Scan(&count))
	if count != 1 {
		t.Fatalf("delivery state rows = %d", count)
	}
	recovered, err := findings.NewSQLStore(database).Delivery(t.Context(), "worker")
	testutil.FailErr(t, "recover delivery", err)
	if recovered.Cursor != 11 || len(recovered.Notes) != 1 || recovered.Notes[0].Summary != "retained contract" {
		t.Fatalf("recovered: %+v", recovered)
	}
}

func TestSQLStore_RecentCursorPagesFiftyFindingsAndReadsByID(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	spawnAt := time.Now().UTC().Add(-time.Minute)
	for i := range 50 {
		detail := ""
		if i == 0 {
			detail = strings.Repeat("d", 1024)
		}
		ok, err := store.Append(t.Context(), "/proj", fmt.Sprintf("worker-%d", i%3), fmt.Sprintf("sum-%02d", i+1), "pkg/f.go", detail)
		testutil.FailErr(t, "append finding", err)
		if !ok {
			t.Fatalf("finding %d not inserted", i)
		}
	}

	cursor := int64(0)
	var seen []int64
	for {
		rows, next, err := store.Recent(t.Context(), "/proj", "", cursor, 9, time.Time{})
		testutil.FailErr(t, "recent page", err)
		if len(rows) == 0 {
			break
		}
		more := len(rows) > 8
		if more {
			rows = rows[:8]
			next = rows[len(rows)-1].ID
		}
		for _, r := range rows {
			seen = append(seen, r.ID)
		}
		cursor = next
		if !more {
			break
		}
	}
	if len(seen) != 50 || seen[0] != 1 || seen[49] != 50 {
		t.Fatalf("paged %d findings, first/last=%v", len(seen), seen)
	}

	sinceRows, sinceNext := recentFindings(t, store, "/proj", "worker-0", 0, 10, spawnAt)
	if len(sinceRows) != 10 || sinceNext <= 10 {
		t.Fatalf("since recent = %d next=%d", len(sinceRows), sinceNext)
	}

	item, err := store.Get(t.Context(), "/proj", 1)
	testutil.FailErr(t, "get finding 1", err)
	if !item.HasBody || len(item.Body) != 1024 {
		t.Fatalf("finding 1 body len=%d hasBody=%v", len(item.Body), item.HasBody)
	}
	if _, err := store.Get(t.Context(), "/proj", 999); !errors.Is(err, findings.ErrNotFound) {
		t.Fatalf("get missing finding err=%v, want ErrNotFound", err)
	}
}

func TestSQLStore_UnboundedListRecentAndSessionNamesPathBeyondOnePage(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	const total = 250
	for i := 1; i <= total; i++ {
		ref := ""
		switch i {
		case 1:
			ref = "oldest/early.go"
		case total:
			ref = "newest/late.go"
		}
		appendFinding(t, store, "/proj", "worker", fmt.Sprintf("finding-%03d", i), ref)
	}

	all := listFindings(t, store, "/proj", 0)
	if len(all) != total {
		t.Fatalf("List(0) returned %d findings, want %d", len(all), total)
	}
	for i, got := range all {
		wantID := int64(i + 1)
		wantSummary := fmt.Sprintf("finding-%03d", i+1)
		if got.ID != wantID || got.Summary != wantSummary {
			t.Fatalf("List(0)[%d] = (ID=%d, Summary=%q), want (ID=%d, Summary=%q)", i, got.ID, got.Summary, wantID, wantSummary)
		}
	}

	recentAll, cursor := recentFindings(t, store, "/proj", "", 0, 0, time.Time{})
	if len(recentAll) != total || cursor != total {
		t.Fatalf("Recent(limit=0) returned %d findings cursor=%d, want %d", len(recentAll), cursor, total)
	}
	for i, got := range recentAll {
		wantID := int64(i + 1)
		wantSummary := fmt.Sprintf("finding-%03d", i+1)
		if got.ID != wantID || got.Summary != wantSummary {
			t.Fatalf("Recent(0)[%d] = (ID=%d, Summary=%q), want (ID=%d, Summary=%q)", i, got.ID, got.Summary, wantID, wantSummary)
		}
	}

	newestFive := listFindings(t, store, "/proj", 5)
	if len(newestFive) != 5 || newestFive[0].ID != total-4 || newestFive[4].ID != total {
		t.Fatalf("List(5) = %+v", newestFive)
	}

	hasOldest, err := findings.SessionNamesPath(t.Context(), store, "/proj", "oldest/early.go")
	testutil.FailErr(t, "check oldest path", err)
	if !hasOldest {
		t.Fatal("SessionNamesPath missed path on oldest finding beyond one page")
	}
	hasNewest, err := findings.SessionNamesPath(t.Context(), store, "/proj", "newest/late.go")
	testutil.FailErr(t, "check newest path", err)
	if !hasNewest {
		t.Fatal("SessionNamesPath missed path on newest finding")
	}
	hasMissing, err := findings.SessionNamesPath(t.Context(), store, "/proj", "missing/file.go")
	testutil.FailErr(t, "check missing path", err)
	if hasMissing {
		t.Fatal("SessionNamesPath reported match for missing path")
	}

	seq, ok := findings.ParseFindingID("/proj", findings.FormatFindingID("/proj", 1))
	if !ok || seq != 1 {
		t.Fatalf("ParseFindingID valid = (%d, %v), want (1, true)", seq, ok)
	}
	if _, ok := findings.ParseFindingID("/proj", "/other:1"); ok {
		t.Fatal("ParseFindingID accepted mismatched session prefix")
	}
	if _, ok := findings.ParseFindingID("/proj", "/proj:0"); ok {
		t.Fatal("ParseFindingID accepted non-positive sequence")
	}
}
