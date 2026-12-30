package shell

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// stagedCopyBroker opens the fixture's root as a program's staged copy.
type stagedCopyBroker struct {
	*copyFixtureBroker
	committed int
}

func (b *stagedCopyBroker) Open(ctx context.Context, operand string, readonly bool) (*Lease, error) {
	lease, err := b.copyFixtureBroker.Open(ctx, operand, readonly)
	if err == nil && operand == "root.db" {
		lease.Staged = func(closed StagedClose) error {
			if closed.Committed {
				b.committed++
			}
			return nil
		}
	}
	return lease, err
}

// Each way a staged write can end, after each way a program can have a copy
// refused on another connection while the write was open, and without one. After
// a refusal nothing reaches the staged copy.
func TestARefusedCopyStopsAnOpenStagedWrite(t *testing.T) {
	const write = "INSERT INTO notes VALUES ('open')"
	execute := func(r *Reader, sql string) error {
		c, err := r.Execute(sql, Parameters{})
		if err != nil {
			return err
		}
		return c.Close()
	}
	repeat := func(r *Reader, sql string) error {
		many, err := r.OpenMany(sql)
		if err != nil {
			return err
		}
		defer many.Close()
		_, err = many.Step(Parameters{Positional: []any{int64(0)}})
		return err
	}
	copies := []struct {
		name string
		copy func(r *Reader) error
	}{
		{"no copy", nil},
		{"new table", func(r *Reader) error {
			return execute(r, "CREATE TABLE kept AS SELECT body FROM records.messages")
		}},
		{"repeated statement", func(r *Reader) error {
			return repeat(r, "INSERT INTO notes SELECT body FROM records.messages WHERE ord>?")
		}},
		{"read by a repeated statement, then saved", func(r *Reader) error {
			if err := execute(r, "CREATE TEMP TABLE seen(body TEXT)"); err != nil {
				return err
			}
			if err := repeat(r, "INSERT INTO seen SELECT body FROM records.messages WHERE ord>?"); err != nil {
				return err
			}
			return repeat(r, "INSERT INTO notes SELECT ?")
		}},
	}
	for _, way := range []struct {
		name       string
		start, end func(r *Reader) error
	}{
		{"commit call", func(r *Reader) error { return r.Begin("") }, (*Reader).Commit},
		{"commit statement", func(r *Reader) error { return execute(r, "BEGIN") }, func(r *Reader) error { return execute(r, "COMMIT") }},
		{"released savepoint", func(r *Reader) error { return execute(r, "SAVEPOINT s") }, func(r *Reader) error { return execute(r, "RELEASE s") }},
		{"statement of its own", nil, nil},
	} {
		for _, c := range copies {
			refused := c.copy != nil
			t.Run(way.name+"/"+c.name, func(t *testing.T) {
				b := &stagedCopyBroker{copyFixtureBroker: newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())}
				_, _, err := runSQL(t, b.copyFixtureBroker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)")
				testutil.FailErr(t, "seed", err)
				cs := NewCopyState()
				open := func() *Reader {
					r, err := OpenStaged(t.Context(), Invocation{Args: []string{"root.db"}, Broker: b, Budget: copyBudget{}, CopyState: cs})
					testutil.FailErr(t, "open staged", err)
					return r
				}
				writer, copier := open(), open()
				if way.start != nil {
					testutil.FailErr(t, "start", way.start(writer))
					testutil.FailErr(t, "write", execute(writer, write))
				}
				if refused {
					attached, err := copier.Execute("ATTACH ? AS records", Parameters{Positional: []any{"records.db"}})
					testutil.FailErr(t, "attach", err)
					testutil.FailErr(t, "end attach", attached.Close())
					if err := c.copy(copier); Kind(err) != RecordsCopyRefused {
						t.Fatalf("copy: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
					}
				}
				if way.end != nil {
					err = way.end(writer)
				} else {
					err = execute(writer, write)
				}
				if refused && Kind(err) != RecordsCopyRefused || !refused && err != nil {
					t.Errorf("end of the write: kind=%q err=%v", Kind(err), err)
				}
				testutil.FailErr(t, "close copier", copier.Close())
				testutil.FailErr(t, "close writer", writer.Close())
				want := 1
				if refused {
					want = 0
				}
				if b.committed != want {
					t.Errorf("staged copy was told of %d commits, want %d", b.committed, want)
				}
				reader := open()
				var rows, kept int
				testutil.FailErr(t, "rows", reader.Conn().QueryRowContext(t.Context(), "SELECT count(*) FROM notes").Scan(&rows))
				testutil.FailErr(t, "objects", reader.Conn().QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_schema WHERE name='kept'").Scan(&kept))
				testutil.FailErr(t, "close reader", reader.Close())
				if rows != want || kept != 0 {
					t.Errorf("staged copy holds %d rows and %d copied tables, want %d and none", rows, kept, want)
				}
			})
		}
	}
}
