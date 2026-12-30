<<<<<<< current
package coordinationrecords_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

type spyFindingsStore struct {
	findings.Store
	listCalls int
	getCalls  int
}

func (s *spyFindingsStore) List(ctx context.Context, sessionID string, max int) ([]findings.Finding, error) {
	s.listCalls++
	return s.Store.List(ctx, sessionID, max)
}

func (s *spyFindingsStore) Get(ctx context.Context, sessionID string, id int64) (findings.Finding, error) {
	s.getCalls++
	return s.Store.Get(ctx, sessionID, id)
}

func TestSharedFindingsReadsAllPagesAndPointLookupsThroughRealSQLStore(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "shared_findings.db")
	const sessionID = "sess-findings-paged"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	realStore := findings.NewSQLStore(sqlDB)

	const total = 250
	for i := 1; i <= total; i++ {
		ref := ""
		if i == 1 {
			ref = "pkg/oldest.go"
		}
		_, err := realStore.Append(t.Context(), sessionID, "worker-a", fmt.Sprintf("note-%03d", i), ref, fmt.Sprintf("body-%03d", i))
		testutil.FailErr(t, "append finding", err)
	}

	spy := &spyFindingsStore{Store: realStore}
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID: sessionID,
		Findings:  spy,
	})

	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "count beyond one page", SQL: "SELECT COUNT(*) FROM shared_findings", Rows: 1, First: "250"},
	})
	if spy.listCalls == 0 {
		t.Fatal("expected full count query to read via List")
	}

	spy.listCalls = 0
	spy.getCalls = 0
	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "oldest by seq", SQL: "SELECT summary, ref FROM shared_findings WHERE seq = 1", Rows: 1, First: "note-001|pkg/oldest.go"},
		{State: "oldest by finding_id", SQL: fmt.Sprintf("SELECT summary, ref FROM shared_findings WHERE finding_id = '%s'", findings.FormatFindingID(sessionID, 1)), Rows: 1, First: "note-001|pkg/oldest.go"},
		{State: "missing seq", SQL: "SELECT summary FROM shared_findings WHERE seq = 999", Rows: 0},
		{State: "mismatched finding_id", SQL: "SELECT summary FROM shared_findings WHERE finding_id = 'other:1'", Rows: 0},
	})
	if spy.listCalls != 0 {
		t.Fatalf("point lookup queries called List %d times, want 0", spy.listCalls)
	}
	if spy.getCalls < 3 {
		t.Fatalf("point lookup queries called Get %d times, want >= 3", spy.getCalls)
	}

	matched, err := findings.SessionNamesPath(t.Context(), realStore, sessionID, "pkg/oldest.go")
	testutil.FailErr(t, "path check on oldest finding", err)
	if !matched {
		t.Fatal("SessionNamesPath missed oldest finding path beyond one page")
=======
package coordinationrecords

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The reader claims a complete answer, so a long session keeps its first rows.
func TestEveryFindingOfTheSessionIsRead(t *testing.T) {
	store := findingstest.New(t, "s")
	const posted = 250
	for i := range posted {
		_, err := store.Append(t.Context(), "s", "coordinator", fmt.Sprint("note ", i), "a.go", "")
		testutil.FailErr(t, "post finding", err)
	}
	var readers recordrelations.Readers
	Bind(&readers, Deps{SessionID: "s", Findings: store})
	rows, _, err := readers.SharedFindings(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read findings", err)
	if len(rows) != posted || rows[0].Summary != "note 0" {
		t.Fatalf("read %d of %d findings", len(rows), posted)
>>>>>>> source
	}
}
