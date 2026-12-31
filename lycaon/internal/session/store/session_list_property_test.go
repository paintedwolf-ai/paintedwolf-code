package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionSummaryPagingMatchesFixtureModel(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	testdbseed.InsertProject(t, sqlDB, "other-project")

	fixtures := seedSummaryStores(t, sqlDB)
	sqlStore := NewSQL(sqlDB)
	sorts := []api.SessionListSort{
		api.SessionListSortActivity,
		api.SessionListSortCreated,
		api.SessionListSortTitle,
		api.SessionListSortPin,
	}
	orders := []api.SessionListOrder{api.SessionListOrderAsc, api.SessionListOrderDesc}
	queries := []string{"", "alpha", "%", "_", `\`}
	yes, no := true, false
	pinnedFilters := []*bool{nil, &yes, &no}

	for _, archived := range []bool{false, true} {
		for _, pinned := range pinnedFilters {
			for _, sortBy := range sorts {
				if sortBy == api.SessionListSortPin && (pinned == nil || !*pinned) {
					continue
				}
				for _, order := range orders {
					for _, titleQuery := range queries {
						q := SummaryQuery{
							ProjectID:  testdbseed.DefaultProjectID,
							Archived:   archived,
							Pinned:     pinned,
							TitleQuery: titleQuery,
							Sort:       sortBy,
							Order:      order,
							Limit:      3,
						}
						name := fmt.Sprintf("archived=%t/pinned=%s/sort=%s/order=%s/query=%q",
							archived, pinnedFilterName(pinned), sortBy, order, titleQuery)
						t.Run(name, func(t *testing.T) {
							assertSummaryPagesMatch(t, sqlStore, fixtures, q)
						})
					}
				}
			}
		}
	}
}

func pinnedFilterName(pinned *bool) string {
	if pinned == nil {
		return "any"
	}
	return fmt.Sprintf("%t", *pinned)
}

func seedSummaryStores(t *testing.T, sqlDB db.Handle) []api.Session {
	var fixtures []api.Session
	t.Helper()
	base := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	for i := 0; i < 30; i++ {
		projectID := testdbseed.DefaultProjectID
		if i%9 == 0 {
			projectID = "other-project"
		}
		sess := api.Session{
			ID:         fmt.Sprintf("session-%02d", i),
			ProjectID:  projectID,
			Title:      summaryFixtureTitle(i),
			Posture:    api.SessionPostureBuild,
			Status:     api.SessionStatusIdle,
			CreatedAt:  base.Add(time.Duration(i%4) * time.Minute),
			ActivityAt: base.Add(time.Duration(i%6) * time.Minute),
			UpdatedAt:  base.Add(time.Duration(i%7) * time.Minute),
		}
		if i%4 == 0 {
			archived := base.Add(time.Hour)
			sess.ArchivedAt = &archived
		} else if i%3 == 1 {
			// Ranks keep the gaps an unpin leaves.
			rank := 40 - i
			sess.PinRank = &rank
		}
		seedSummarySession(t, sqlDB, sess)
		fixtures = append(fixtures, sess)
	}
	for i := 0; i < 4; i++ {
		sess := api.Session{
			ID:              fmt.Sprintf("child-%02d", i),
			ProjectID:       testdbseed.DefaultProjectID,
			ParentSessionID: "session-01",
			Title:           "alpha child",
			Posture:         api.SessionPostureBuild,
			Status:          api.SessionStatusIdle,
			CreatedAt:       base,
			ActivityAt:      base,
			UpdatedAt:       base,
		}
		seedSummarySession(t, sqlDB, sess)
		fixtures = append(fixtures, sess)
	}
	return fixtures
}

func summaryFixtureTitle(i int) string {
	switch i % 5 {
	case 0:
		return fmt.Sprintf("Alpha %02d", i)
	case 1:
		return fmt.Sprintf("literal_%02d", i)
	case 2:
		return fmt.Sprintf("percent%%%02d", i)
	case 3:
		return `path\name`
	default:
		return "same"
	}
}

func seedSummarySession(t *testing.T, sqlDB db.Handle, sess api.Session) {
	t.Helper()
	var parent any
	if sess.ParentSessionID != "" {
		parent = sess.ParentSessionID
	}
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, project_id, owner_person_id, title, posture, status, parent_session_id,
			archived_at, pin_rank, created_at, activity_at, updated_at, root_session_id, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?6, ?1), CASE WHEN ?6 IS NULL THEN 'agent' END)
	`, sess.ID, sess.ProjectID, sess.Title, sess.Posture, sess.Status, parent,
		nullableSummaryTime(sess.ArchivedAt), sess.PinRank, timelayout.Format(sess.CreatedAt),
		timelayout.Format(sess.ActivityAt), timelayout.Format(sess.UpdatedAt))
	testutil.FailErr(t, "insert session summary fixture", err)
}

func nullableSummaryTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return timelayout.Format(*value)
}

func assertSummaryPagesMatch(t *testing.T, sqlStore *Repositories, fixtures []api.Session, q SummaryQuery) {
	t.Helper()
	var expected []api.Session
	for _, row := range fixtures {
		if row.ProjectID != q.ProjectID || row.ParentSessionID != "" || (row.ArchivedAt != nil) != q.Archived {
			continue
		}
		if q.Pinned != nil && (row.PinRank != nil) != *q.Pinned {
			continue
		}
		if !strings.Contains(strings.ToLower(row.Title), strings.ToLower(q.TitleQuery)) {
			continue
		}
		expected = append(expected, row)
	}
	value := func(row api.Session) string {
		switch q.Sort {
		case api.SessionListSortCreated:
			return timelayout.Format(row.CreatedAt)
		case api.SessionListSortTitle:
			return strings.ToLower(row.Title)
		case api.SessionListSortPin:
			return fmt.Sprintf("%020d", *row.PinRank)
		default:
			return timelayout.Format(row.ActivityAt)
		}
	}
	sort.Slice(expected, func(i, j int) bool {
		left, right := value(expected[i]), value(expected[j])
		if left == right {
			left, right = expected[i].ID, expected[j].ID
		}
		if q.Order == api.SessionListOrderAsc {
			return left < right
		}
		return left > right
	})
	expectedIDs := make([]string, 0, len(expected))
	for _, row := range expected {
		expectedIDs = append(expectedIDs, row.ID)
	}
	actualIDs := make([]string, 0, len(expected))
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		page, err := sqlStore.Sessions.ListProjectSummaries(t.Context(), q)
		testutil.FailErr(t, "list SQL page", err)
		if page.Total != len(expectedIDs) {
			t.Fatalf("total = %d, want %d", page.Total, len(expectedIDs))
		}
		actualIDs = append(actualIDs, summaryIDs(page.Sessions)...)
		if page.Next == nil {
			if !reflect.DeepEqual(actualIDs, expectedIDs) {
				t.Fatalf("session IDs = %v, want %v", actualIDs, expectedIDs)
			}
			return
		}
		q.After = page.Next
	}
	t.Fatal("pagination did not terminate")
}

func summaryIDs(rows []api.SessionSummary) []string {
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	return ids
}

func TestSessionSummaryTitlePagingAndSearchWithAccentedTitles(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	sqlStore := NewSQL(sqlDB)
	base := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

	seeded := []struct {
		id    string
		title string
	}{
		{id: "s-e-upper", title: "Éclair"},
		{id: "s-o-upper", title: "Öl"},
		{id: "s-e-lower", title: "éclair"},
		{id: "s-alpha", title: "Alpha"},
		{id: "s-beta", title: "beta"},
		{id: "s-zeta", title: "Zeta"},
	}
	for i, item := range seeded {
		seedSummarySession(t, sqlDB, api.Session{
			ID:         item.id,
			ProjectID:  testdbseed.DefaultProjectID,
			Title:      item.title,
			Posture:    api.SessionPostureBuild,
			Status:     api.SessionStatusIdle,
			CreatedAt:  base.Add(time.Duration(i) * time.Minute),
			ActivityAt: base.Add(time.Duration(i) * time.Minute),
			UpdatedAt:  base.Add(time.Duration(i) * time.Minute),
		})
	}

	collectAll := func(order api.SessionListOrder) []string {
		q := SummaryQuery{
			ProjectID: testdbseed.DefaultProjectID,
			Sort:      api.SessionListSortTitle,
			Order:     order,
			Limit:     1,
		}
		var ids []string
		for step := 0; step < 20; step++ {
			page, err := sqlStore.Sessions.ListProjectSummaries(t.Context(), q)
			testutil.FailErr(t, "list single-title page", err)
			if page.Total != len(seeded) {
				t.Fatalf("order=%s step=%d total = %d, want %d", order, step, page.Total, len(seeded))
			}
			ids = append(ids, summaryIDs(page.Sessions)...)
			if page.Next == nil {
				return ids
			}
			q.After = page.Next
		}
		t.Fatalf("order=%s pagination did not terminate; collected=%v", order, ids)
		return nil
	}

	ascIDs := collectAll(api.SessionListOrderAsc)
	descIDs := collectAll(api.SessionListOrderDesc)

	if len(ascIDs) != len(seeded) {
		t.Fatalf("asc collected %d ids (%v), want %d", len(ascIDs), ascIDs, len(seeded))
	}
	if len(descIDs) != len(seeded) {
		t.Fatalf("desc collected %d ids (%v), want %d", len(descIDs), descIDs, len(seeded))
	}
	seen := map[string]bool{}
	for i, id := range ascIDs {
		if seen[id] {
			t.Fatalf("duplicate session id %q in asc paging: %v", id, ascIDs)
		}
		seen[id] = true
		wantDesc := ascIDs[len(ascIDs)-1-i]
		if descIDs[i] != wantDesc {
			t.Fatalf("desc[%d] = %q, want reverse of asc %q (asc=%v desc=%v)", i, descIDs[i], wantDesc, ascIDs, descIDs)
		}
	}

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{query: "É", want: []string{"s-e-lower", "s-e-upper"}},
		{query: "é", want: []string{"s-e-lower", "s-e-upper"}},
		{query: "Ö", want: []string{"s-o-upper"}},
		{query: "ö", want: []string{"s-o-upper"}},
		{query: "alpha", want: []string{"s-alpha"}},
		{query: "BETA", want: []string{"s-beta"}},
	} {
		page, err := sqlStore.Sessions.ListProjectSummaries(t.Context(), SummaryQuery{
			ProjectID:  testdbseed.DefaultProjectID,
			TitleQuery: tc.query,
			Sort:       api.SessionListSortTitle,
			Order:      api.SessionListOrderAsc,
			Limit:      10,
		})
		testutil.FailErr(t, "search "+tc.query, err)
		got := summaryIDs(page.Sessions)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("TitleQuery=%q got %v, want %v", tc.query, got, tc.want)
		}
	}
}

func TestSessionSummaryTitleFoldAcrossSingleRowPages(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	sessions := NewSQL(database).Sessions
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	// Lowercasing alone puts final sigma before ordinary sigma, opposite
	// the order of the IDs that must break the tie.
	for id, title := range map[string]string{"a": "ΟΣ", "b": "ος", "c": "I", "d": "i", "e": "ı", "f": "İ"} {
		seedSummarySession(t, database, api.Session{
			ID: id, ProjectID: testdbseed.DefaultProjectID, Title: title,
			Posture: api.SessionPostureBuild, Status: api.SessionStatusIdle,
			CreatedAt: now, ActivityAt: now, UpdatedAt: now,
		})
	}
	for _, tc := range []struct {
		query string
		ids   []string
	}{
		{"Ο", []string{"a", "b"}},
		{"ΟΣ", []string{"a", "b"}},
		{"ος", []string{"a", "b"}},
		{"i", []string{"c", "d", "f"}},
		{"İ", []string{"c", "d", "f"}},
		{"ı", []string{"e"}},
	} {
		for _, order := range []api.SessionListOrder{api.SessionListOrderAsc, api.SessionListOrderDesc} {
			t.Run(tc.query+"/"+string(order), func(t *testing.T) {
				q := SummaryQuery{
					ProjectID: testdbseed.DefaultProjectID, TitleQuery: tc.query,
					Sort: api.SessionListSortTitle, Order: order, Limit: 1,
				}
				for i := range tc.ids {
					index := i
					if order == api.SessionListOrderDesc {
						index = len(tc.ids) - 1 - i
					}
					page, err := sessions.ListProjectSummaries(t.Context(), q)
					testutil.FailErr(t, "list one title", err)
					if page.Total != len(tc.ids) || len(page.Sessions) != 1 || page.Sessions[0].ID != tc.ids[index] {
						t.Fatalf("page %d: total=%d ids=%v, want total=%d id=%s", i, page.Total, summaryIDs(page.Sessions), len(tc.ids), tc.ids[index])
					}
					if (page.Next != nil) != (i+1 < len(tc.ids)) {
						t.Fatalf("page %d: unexpected continuation %v", i, page.Next)
					}
					q.After = page.Next
				}
			})
		}
	}
}

func TestPlainSQLiteDriverExecutesSchemaAndWritesSessionsWithoutTitleFold(t *testing.T) {
	app := testdbfixture.Open(t, "app.db")
	var folded string
	testutil.FailErr(t, "use app title function", app.QueryRowContext(t.Context(), `SELECT title_fold('É')`).Scan(&folded))

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "db", "schema.sql"))
	testutil.FailErr(t, "read schema.sql", err)

	plainDB, err := sql.Open("sqlite", "file:plain-schema-check?mode=memory&cache=private")
	testutil.FailErr(t, "open plain sqlite", err)
	defer func() { _ = plainDB.Close() }()
	plainDB.SetMaxOpenConns(1)

	_, err = plainDB.ExecContext(t.Context(), string(schemaBytes))
	testutil.FailErr(t, "exec schema.sql on plain sqlite driver", err)

	// Plain driver must NOT know the app-scoped title_fold function.
	if err := plainDB.QueryRowContext(t.Context(), `SELECT title_fold('É')`).Scan(&folded); err == nil {
		t.Fatalf("plain sqlite driver unexpectedly registered title_fold (returned %q)", folded)
	}

	// Plain driver must be able to insert and rename a session cleanly.
	now := "2026-06-01T12:00:00Z"
	_, err = plainDB.ExecContext(t.Context(), `INSERT INTO people(id, role, created_at) VALUES ('owner-1', 'owner', ?)`, now)
	testutil.FailErr(t, "insert owner", err)
	_, err = plainDB.ExecContext(t.Context(), `INSERT INTO projects(id, last_opened_at, created_at) VALUES ('proj-1', ?, ?)`, now, now)
	testutil.FailErr(t, "insert project", err)
	_, err = plainDB.ExecContext(t.Context(), `INSERT INTO sessions(id, project_id, owner_person_id, title, posture, status, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('sess-1', 'proj-1', 'owner-1', 'Éclair', 'build', 'idle', ?, ?, ?, 'sess-1', 'agent')`, now, now, now)
	testutil.FailErr(t, "insert session on plain sqlite driver", err)
	_, err = plainDB.ExecContext(t.Context(), `UPDATE sessions SET title = 'éclair renamed', updated_at = ? WHERE id = 'sess-1'`, now)
	testutil.FailErr(t, "rename session on plain sqlite driver", err)

	var gotTitle string
	testutil.FailErr(t, "read renamed title", plainDB.QueryRowContext(t.Context(), `SELECT title FROM sessions WHERE id = 'sess-1'`).Scan(&gotTitle))
	if gotTitle != "éclair renamed" {
		t.Fatalf("renamed title = %q, want %q", gotTitle, "éclair renamed")
	}
}
