package coordinationrecords_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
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
	realStore := findingstest.Over(sqlDB, findings.NewSQLStore(sqlDB))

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

	t.Run("count beyond one page", func(t *testing.T) {
		spy.listCalls = 0
		spy.getCalls = 0
		recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
			{State: "count beyond one page", SQL: "SELECT COUNT(*) FROM shared_findings", Rows: 1, First: "250"},
		})
		if spy.listCalls == 0 {
			t.Fatal("expected full count query to read via List")
		}
	})

	for _, tc := range []struct {
		name     string
		answer   recordtest.Answer
		wantGets int
	}{
		{
			name:     "oldest by seq",
			answer:   recordtest.Answer{State: "oldest by seq", SQL: "SELECT summary, ref FROM shared_findings WHERE seq = 1", Rows: 1, First: "note-001|pkg/oldest.go"},
			wantGets: 1,
		},
		{
			name:     "oldest by finding_id",
			answer:   recordtest.Answer{State: "oldest by finding_id", SQL: fmt.Sprintf("SELECT summary, ref FROM shared_findings WHERE finding_id = '%s'", findings.FormatFindingID(sessionID, 1)), Rows: 1, First: "note-001|pkg/oldest.go"},
			wantGets: 1,
		},
		{
			name:     "missing seq",
			answer:   recordtest.Answer{State: "missing seq", SQL: "SELECT summary FROM shared_findings WHERE seq = 999", Rows: 0},
			wantGets: 1,
		},
		{
			name:     "mismatched finding_id",
			answer:   recordtest.Answer{State: "mismatched finding_id", SQL: "SELECT summary FROM shared_findings WHERE finding_id = 'other:1'", Rows: 0},
			wantGets: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy.listCalls = 0
			spy.getCalls = 0
			recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{tc.answer})
			if spy.listCalls != 0 {
				t.Fatalf("point lookup %q called List %d times, want 0", tc.name, spy.listCalls)
			}
			if spy.getCalls != tc.wantGets {
				t.Fatalf("point lookup %q called Get %d times, want %d", tc.name, spy.getCalls, tc.wantGets)
			}
		})
	}

	matched, err := findings.SessionNamesPath(t.Context(), realStore, sessionID, "pkg/oldest.go")
	testutil.FailErr(t, "path check on oldest finding", err)
	if !matched {
		t.Fatal("SessionNamesPath missed oldest finding path beyond one page")
	}
}
