// Package progresstest writes plans for tests.
package progresstest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Store writes plan rows as a commit of the plan relations does.
type Store struct {
	*progress.SQLStore
	database db.Handle
}

func New(t testing.TB, sessionIDs ...string) *Store {
	t.Helper()
	database := testdbfixture.Open(t, "progress.db")
	for _, id := range sessionIDs {
		testdbseed.InsertWorkflowRun(t, database, "run-"+id, id, testdbseed.DefaultProjectID)
	}
	return Over(database, progress.NewSQLStore(database, sessionstore.NewSQL(database)))
}

// Over writes through a store that a test already has.
func Over(database db.Handle, store *progress.SQLStore) *Store {
	return &Store{SQLStore: store, database: database}
}

// Item is a plan item with the check it declares, if any.
type Item struct {
	Label, State string
	Objective    *progress.ObjectiveSpec
}

// Change is what a commit does to an item that exists. Nil leaves a column as it is.
type Change struct {
	ID           string
	Label, State *string
	Objective    *progress.ObjectiveSpec
}

// Edit is one commit of plan rows.
type Edit struct {
	// Replace takes every present item out and puts these in.
	Replace []Item
	Add     []Item
	Update  []Change
	Remove  []string
}

// Turn is the turn that asks for an edit.
type Turn struct {
	ID         string
	ReportTurn bool
	// RunID binds the plan to a workflow run first.
	RunID string
}

// Result is the plan after an edit and the IDs of its new items.
type Result struct {
	Snapshot     progress.Snapshot
	AddedItemIDs []string
}

// Apply commits an edit.
func (s *Store) Apply(ctx context.Context, sessionID string, edit Edit, turn Turn) (Result, error) {
	if turn.RunID != "" {
		if _, err := s.BindRun(ctx, sessionID, turn.RunID, false); err != nil {
			return Result{}, err
		}
	}
	before, err := s.Snapshot(ctx, sessionID)
	if err != nil {
		return Result{}, err
	}
	writes := progress.Writes{TurnID: turn.ID, ReportTurn: turn.ReportTurn}
	var out Result
	check := func(item uint64, spec *progress.ObjectiveSpec) error {
		if spec == nil {
			return nil
		}
		number, err := s.MintCheck(ctx, sessionID)
		writes.Checks = append(writes.Checks, progress.CheckWrite{Number: uint64(number), Item: item, Spec: *spec})
		return err
	}
	remove := edit.Remove
	if len(edit.Replace) > 0 {
		for _, row := range before.Rows {
			remove = append(slices.Clone(remove), row.ID)
		}
	}
	for _, id := range remove {
		write, err := present(before, id)
		if err != nil {
			return Result{}, err
		}
		write.Remove = true
		writes.Items = append(writes.Items, write)
	}
	for _, change := range edit.Update {
		write, err := present(before, change.ID)
		if err != nil {
			return Result{}, err
		}
		if change.Label != nil {
			write.Label = *change.Label
		}
		if change.State != nil {
			write.State = *change.State
		}
		writes.Items = append(writes.Items, write)
		if err := check(write.Number, change.Objective); err != nil {
			return Result{}, err
		}
	}
	for _, item := range slices.Concat(edit.Replace, edit.Add) {
		number, err := s.MintItem(ctx, sessionID)
		if err != nil {
			return Result{}, err
		}
		if item.State == "" {
			item.State = progress.ProgressStatePending
		}
		writes.Items = append(writes.Items, progress.ItemWrite{Number: uint64(number), Label: item.Label, State: item.State})
		out.AddedItemIDs = append(out.AddedItemIDs, progress.ItemID(uint64(number)))
		if err := check(uint64(number), item.Objective); err != nil {
			return Result{}, err
		}
	}
	if err := s.Write(ctx, sessionID, writes); err != nil {
		return Result{}, err
	}
	out.Snapshot, err = s.Snapshot(context.WithoutCancel(ctx), sessionID)
	return out, err
}

// See records an observation of a check and returns the plan it leaves.
func (s *Store) See(ctx context.Context, sessionID string, seen progress.Observed) (Result, error) {
	if _, err := s.Observe(ctx, sessionID, seen); err != nil {
		return Result{}, err
	}
	snapshot, err := s.Snapshot(ctx, sessionID)
	return Result{Snapshot: snapshot}, err
}

// Write commits writes as they are and then announces them, as the commit of
// rows does: no longer holding the plan, and whatever became of the caller.
func (s *Store) Write(ctx context.Context, sessionID string, writes progress.Writes) error {
	if err := s.commit(ctx, sessionID, writes); err != nil {
		return err
	}
	return s.Announce(context.WithoutCancel(ctx), sessionID)
}

func (s *Store) commit(ctx context.Context, sessionID string, writes progress.Writes) error {
	release, err := s.Hold(ctx, sessionID)
	if err != nil {
		return err
	}
	defer release()
	return db.InTx(ctx, s.database, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := s.WriteTx(ctx, tx, sessionID, writes)
		return err
	})
}

// present is an update of an item that changes nothing yet.
func present(plan progress.Snapshot, id string) (progress.ItemWrite, error) {
	at := slices.IndexFunc(plan.Rows, func(r progress.Row) bool { return r.ID == id })
	if at < 0 {
		return progress.ItemWrite{}, errors.New("the plan has no item " + id)
	}
	number, err := progress.ItemNumber(id)
	was := progress.ItemWrite{Number: number, Label: plan.Rows[at].Label, State: plan.Rows[at].State}
	write := was
	write.Was = &was
	return write, err
}

// SeedRows replaces the plan.
func SeedRows(t testing.TB, store progress.Store, sessionID string, items ...Item) progress.Snapshot {
	t.Helper()
	out, err := writable(t, store).Apply(t.Context(), sessionID, Edit{Replace: items}, Turn{})
	testutil.FailErr(t, "write plan items", err)
	return out.Snapshot
}

// UpdateRows changes items of the plan.
func UpdateRows(t testing.TB, store progress.Store, sessionID string, changes ...Change) progress.Snapshot {
	t.Helper()
	out, err := writable(t, store).Apply(t.Context(), sessionID, Edit{Update: changes}, Turn{})
	testutil.FailErr(t, "change plan items", err)
	return out.Snapshot
}

func writable(t testing.TB, store progress.Store) *Store {
	t.Helper()
	out, ok := store.(*Store)
	if !ok {
		t.Fatalf("%T writes no plan rows; make it with progresstest.Over", store)
	}
	return out
}

func State(s string) *string { return &s }

func Label(s string) *string { return &s }

// Unaccounted lists the worker results that a session has not accounted for.
func Unaccounted(closure interface {
	Reconciliation(session string) *progress.Reconciliation
}, session string) []progress.UnaccountedResult {
	if open := closure.Reconciliation(session); open != nil {
		return open.Unaccounted
	}
	return nil
}
