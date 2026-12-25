package shell

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Two sqlite3 of one command overlap. The refusal of one must neither touch the
// other's connection nor let its open work be saved.
func TestARefusedCopyStopsAnOverlappingCommit(t *testing.T) {
	const refusedCopy = "ATTACH 'records.db' AS records; INSERT INTO notes SELECT body FROM records.messages"
	for _, point := range []string{"writer", "commit"} {
		t.Run(point, func(t *testing.T) {
			open := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
			refused := newCopyFixtureBroker(t, "root-B", "rec-actor-1", copyTestReaders())
			for id, b := range map[string]*copyFixtureBroker{"seed-a": open, "seed-b": refused} {
				_, _, err := runSQL(t, b, nil, id, "root.db", "CREATE TABLE notes(val TEXT)")
				testutil.FailErr(t, id, err)
			}
			waiting, proceed := make(chan struct{}), make(chan struct{})
			pause := func() { waiting <- struct{}{}; <-proceed }
			if point == "writer" {
				open.onAcquire = pause
			} else {
				open.onPublish = pause
			}
			cs := NewCopyState()
			ended := make(chan error, 1)
			go func() {
				_, _, err := runSQL(t, open, cs, "overlapping", "root.db", "INSERT INTO notes VALUES ('open')")
				ended <- err
			}()
			<-waiting
			_, _, err := runSQL(t, refused, cs, "refused", "root.db", refusedCopy)
			if Kind(err) != RecordsCopyRefused {
				t.Errorf("copy: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
			}
			close(proceed)
			if err := <-ended; Kind(err) != RecordsCopyRefused {
				t.Fatalf("overlapping write: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
			}
			open.onAcquire, open.onPublish = nil, nil
			for name, b := range map[string]*copyFixtureBroker{"overlapping": open, "refused": refused} {
				checkSavedState(t, name, b)
			}
		})
	}
}

// checkSavedState wants no row in notes and no receipt past the stored generation.
func checkSavedState(t *testing.T, name string, b *copyFixtureBroker) {
	t.Helper()
	ctx := t.Context()
	s, err := openWorkspace(ctx, Invocation{Broker: b, Budget: copyBudget{}}, "root.db", true)
	testutil.FailErr(t, "open "+name, err)
	defer func() { _ = s.close(context.WithoutCancel(ctx)) }()
	for what, query := range map[string]string{
		"saved rows":      "SELECT count(*) FROM notes",
		"future receipts": "SELECT count(*) FROM howl_commits WHERE generation>(SELECT generation FROM howl_owner)",
		"future counts":   "SELECT count(*) FROM howl_affected WHERE generation>(SELECT generation FROM howl_owner)",
	} {
		var n int
		testutil.FailErr(t, what, s.store.c.QueryRowContext(ctx, query).Scan(&n))
		if n != 0 {
			t.Errorf("%s: %d %s, want none", name, n, what)
		}
	}
}

func TestACommitBeforeTheRefusalStands(t *testing.T) {
	b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	cs := NewCopyState()
	_, _, err := runSQL(t, b, cs, "first", "root.db", "CREATE TABLE notes(val TEXT); INSERT INTO notes VALUES ('kept')")
	testutil.FailErr(t, "first write", err)
	if _, _, err := runSQL(t, b, cs, "copy", "root.db", "ATTACH 'records.db' AS records; INSERT INTO notes SELECT body FROM records.messages"); Kind(err) != RecordsCopyRefused {
		t.Fatalf("copy: %v, want %q", err, RecordsCopyRefused)
	}
	if _, out, err := runSQL(t, b, nil, "read", "root.db", "SELECT val FROM notes"); err != nil || out != "kept\n" {
		t.Fatalf("notes = %q, %v, want the row committed before the refusal", out, err)
	}
}

// A program that only reads has nothing to save, so a refusal beside it leaves
// its rows as they are.
func TestARefusedCopyLeavesAnOverlappingReadAlone(t *testing.T) {
	b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	_, _, err := runSQL(t, b, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT); INSERT INTO notes VALUES ('kept')")
	testutil.FailErr(t, "seed", err)
	cs := NewCopyState()
	if err := cs.CheckWrite("elsewhere", []string{"messages"}); err == nil {
		t.Fatal("control failed: the copy was not refused")
	}
	for _, sql := range []string{"SELECT val FROM notes", "BEGIN; SELECT val FROM notes; COMMIT"} {
		if _, out, err := runSQL(t, b, cs, "read", "root.db", sql); err != nil || out != "kept\n" {
			t.Errorf("%s: out=%q err=%v, want the saved row", sql, out, err)
		}
	}
}
