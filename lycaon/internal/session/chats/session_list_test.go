package chats

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionListCursorFollowsTitleEquivalence(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "chats.db")
	sessions := store.NewSQL(database).Sessions
	service := New(sessions, nil, nil, nil, nil, Lifecycle{})
	// Two ordinary sigmas guarantee a cursor even on a store that misses
	// the final sigma. The second request then exercises cursor validation.
	for id, title := range map[string]string{"a": "ΟΣ", "b": "οσ", "c": "ος", "d": "I", "e": "i", "f": "ı"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "set title", sessions.UpdateSession(ctx, id, func(s *api.Session) { s.Title = title }))
	}
	for _, tc := range []struct {
		from, to string
		valid    bool
	}{
		{"ΟΣ", "ος", true},
		{"i", "ı", false},
	} {
		t.Run(tc.from, func(t *testing.T) {
			q := store.SummaryQuery{
				ProjectID: testdbseed.DefaultProjectID, TitleQuery: tc.from,
				Sort: api.SessionListSortTitle, Order: api.SessionListOrderAsc, Limit: 1,
			}
			first, err := service.ListProjectSessions(ctx, q)
			testutil.FailErr(t, "first page", err)
			if first.NextCursor == "" || len(first.Sessions) != 1 {
				t.Fatalf("missing first page or cursor: %+v", first)
			}
			q.Cursor, q.TitleQuery = first.NextCursor, tc.to
			next, err := service.ListProjectSessions(ctx, q)
			if !tc.valid {
				if !errors.Is(err, ErrInvalidSessionListCursor) {
					t.Fatalf("cursor for another search: %v", err)
				}
				return
			}
			testutil.FailErr(t, "continue equivalent search", err)
			if first.Total != 3 || next.Total != 3 || first.Sessions[0].ID != "a" || len(next.Sessions) != 1 || next.Sessions[0].ID != "b" {
				t.Fatalf("inconsistent pages: first=%+v next=%+v", first, next)
			}
		})
	}
}
