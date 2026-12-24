package findings_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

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

func listFindings(t *testing.T, store *findings.SQLStore, sessionID string) []findings.Shared {
	t.Helper()
	rows, err := store.Shared(context.Background(), findings.SharedQuery{RootSession: sessionID})
	testutil.FailErr(t, "list findings", err)
	return rows
}

func TestSQLStore_AppendAndList(t *testing.T) {
	store := newFindingsStore(t, "/proj")
	pd := "/proj"
	appendFinding(t, store, pd, "job-a", "found the score class", "score.py")
	appendFinding(t, store, pd, "job-b", "wired the sound manager", "sound.py")

	got := listFindings(t, store, pd)
	if len(got) != 2 {
		t.Fatalf("list = %d want 2", len(got))
	}
	if got[1].Summary != "wired the sound manager" {
		t.Fatalf("newest = %+v", got[1])
	}
	if got[0].Ref != "score.py" {
		t.Fatalf("oldest ref = %q want score.py", got[0].Ref)
	}
}

func TestSQLStore_ScopedByProject(t *testing.T) {
	store := newFindingsStore(t, "/proj-a", "/proj-b")
	appendFinding(t, store, "/proj-a", "job", "note a", "")
	appendFinding(t, store, "/proj-b", "job", "note b", "")
	if got := listFindings(t, store, "/proj-a"); len(got) != 1 || got[0].Summary != "note a" {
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
	if got := listFindings(t, store, session); len(got) != 1 {
		t.Fatalf("list = %d want 1", len(got))
	}
}

// Pages over a chat's findings hold each one once, in order, and one read by
// its sequence keeps its whole detail and never comes from another chat.
func TestSharedPagesAndSelectsOne(t *testing.T) {
	store := newFindingsStore(t, "/proj", "/other")
	detail := strings.Repeat("d", 1024)
	for i := range 50 {
		_, err := store.Append(t.Context(), "/proj", "worker", fmt.Sprintf("sum-%02d", i), "f.go", detail)
		testutil.FailErr(t, "append finding", err)
	}
	var seen []string
	for after := int64(0); ; {
		rows, err := store.Shared(t.Context(), findings.SharedQuery{RootSession: "/proj", After: after, Limit: 9})
		testutil.FailErr(t, "read page", err)
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if row.Body != "" || !row.HasBody || row.ID <= after {
				t.Fatalf("page row = %+v after %d", row, after)
			}
			seen, after = append(seen, row.Summary), row.ID
		}
	}
	if len(seen) != 50 || seen[0] != "sum-00" || seen[49] != "sum-49" {
		t.Fatalf("pages held %v", seen)
	}
	for root, want := range map[string]int{"/proj": 1, "/other": 0} {
		rows, err := store.Shared(t.Context(), findings.SharedQuery{RootSession: root, Seq: 1, WithBody: true})
		testutil.FailErr(t, "read one", err)
		if len(rows) != want || want == 1 && rows[0].Body != detail {
			t.Fatalf("%s: selected %d findings", root, len(rows))
		}
	}
}
