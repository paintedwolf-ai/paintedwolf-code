// Package findingstest records findings on a fixture database.
package findingstest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
)

// Store is a findings store that a test can also record findings in.
type Store struct {
	*findings.SQLStore
	database db.Handle
}

// New returns the store on a fresh fixture database in which each named
// session exists.
func New(t testing.TB, sessionIDs ...string) *Store {
	t.Helper()
	database := testdbfixture.Open(t, "findings.db")
	for _, id := range sessionIDs {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	return Over(database, findings.NewSQLStore(database))
}

// Over records findings through a store that a test already has.
func Over(database db.Handle, store *findings.SQLStore) *Store {
	return &Store{SQLStore: store, database: database}
}

// Append records one finding as its relation does and reports whether it is new.
func (s *Store) Append(ctx context.Context, sessionID, agent, summary, ref, body string) (bool, error) {
	prepared, err := json.Marshal(map[string]any{
		"root_session": sessionID, "author": agent, "note": findings.Note{Summary: summary, Body: body, Ref: ref},
	})
	if err != nil {
		return false, err
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	service := &findings.RowService{Store: s.SQLStore}
	rows, err := service.Apply(ctx, tx, recordcommits.Commit{}, []recordrelations.WriteRequest{{
		Relation: recordrelations.SharedFindings, Op: recordrelations.RequestInsert, Prepared: prepared,
	}})
	if err != nil {
		return false, err
	}
	if len(rows) != 1 {
		return false, fmt.Errorf("one finding gave %d results", len(rows))
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	service.Committed(ctx, recordcommits.Commit{}, rows)
	return rows[0].Changed, nil
}
