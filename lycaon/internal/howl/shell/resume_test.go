package shell

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A stray '-' or '/' after an earlier statement starts its own statement at
// its own offset instead of slicing the short buffer at the previous offset.
func TestBatchOperatorStartReportsEarlierCommitAndLine(t *testing.T) {
	for _, op := range []string{"-", "/"} {
		t.Run(op, func(t *testing.T) {
			h := graphHost(t)
			script := "/* heading */ CREATE TABLE kept(i);\n" + op + ";"
			res, err := Run(t.Context(), Invocation{
				Args:        []string{mainPath},
				Stdin:       strings.NewReader(script),
				Broker:      h,
				Budget:      h,
				OperationID: "op-" + op,
				AdmitWrite:  admitAll,
			})
			var stop *StatementError
			if !errors.As(err, &stop) {
				t.Fatalf("expected StatementError, got %v", err)
			}
			if len(res.Commits) != 1 {
				t.Fatalf("commits = %d, want 1", len(res.Commits))
			}
			if stop.At.Line != 2 || stop.At.Text != op {
				t.Errorf("stop.At = %+v, want line 2 text %q", stop.At, op)
			}
			if stop.Resume == nil || stop.Resume.Saved || stop.Resume.Line != 2 || stop.Resume.Text != op {
				t.Errorf("stop.Resume = %+v, want unsaved line 2 text %q", stop.Resume, op)
			}
		})
	}
}

// TempRows reflects only temporary rows that survived their transaction and
// whose table still exists.
func TestTempRowsFollowsTransactionAndDrops(t *testing.T) {
	seed := func(t *testing.T) *testHost {
		t.Helper()
		h := graphHost(t)
		_, err := Run(t.Context(), Invocation{
			Args:        []string{mainPath, "CREATE TABLE saved(i INTEGER); INSERT INTO saved VALUES(1);"},
			Broker:      h,
			Budget:      h,
			OperationID: "seed",
			AdmitWrite:  admitAll,
		})
		testutil.FailErr(t, "seed", err)
		return h
	}

	cases := []struct {
		name     string
		script   string
		wantRows bool
	}{
		{
			name:     "full rollback",
			script:   "CREATE TEMP TABLE scratch(i INTEGER);\nBEGIN;\nINSERT INTO scratch SELECT i FROM saved;\nROLLBACK;\nSELECT * FROM no_such_table;",
			wantRows: false,
		},
		{
			name:     "savepoint rollback",
			script:   "CREATE TEMP TABLE scratch(i INTEGER);\nBEGIN;\nSAVEPOINT sp;\nINSERT INTO scratch SELECT i FROM saved;\nROLLBACK TO sp;\nCOMMIT;\nSELECT * FROM no_such_table;",
			wantRows: false,
		},
		{
			name:     "dropped filled table leaves empty table clean",
			script:   "CREATE TEMP TABLE filled AS SELECT i FROM saved;\nCREATE TEMP TABLE scratch(i INTEGER);\nDROP TABLE filled;\nSELECT * FROM no_such_table;",
			wantRows: false,
		},
		{
			name:     "committed filled table counts",
			script:   "CREATE TEMP TABLE filled AS SELECT i FROM saved;\nSELECT * FROM no_such_table;",
			wantRows: true,
		},
		{
			name:     "rolled-back drop keeps filled table",
			script:   "CREATE TEMP TABLE filled AS SELECT i FROM saved;\nBEGIN;\nDROP TABLE filled;\nROLLBACK;\nSELECT * FROM no_such_table;",
			wantRows: true,
		},
		{
			name:     "renamed filled table stays filled",
			script:   "CREATE TEMP TABLE filled AS SELECT i FROM saved;\nALTER TABLE filled RENAME TO renamed;\nSELECT * FROM no_such_table;",
			wantRows: true,
		},
		{
			name:     "dropped renamed filled table leaves empty table clean",
			script:   "CREATE TEMP TABLE filled AS SELECT i FROM saved;\nCREATE TEMP TABLE scratch(i INTEGER);\nALTER TABLE filled RENAME TO renamed;\nDROP TABLE renamed;\nSELECT * FROM no_such_table;",
			wantRows: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := seed(t)
			_, err := Run(t.Context(), Invocation{
				Args:        []string{mainPath},
				Stdin:       strings.NewReader(tc.script),
				Broker:      h,
				Budget:      h,
				OperationID: "run-" + tc.name,
				AdmitWrite:  admitAll,
			})
			var stop *StatementError
			if !errors.As(err, &stop) || stop.Resume == nil {
				t.Fatalf("expected StatementError with Resume, got %v", err)
			}
			if !stop.Resume.Lost.TempTables {
				t.Errorf("Lost.TempTables = false, want true (resume=%+v)", stop.Resume)
			}
			if stop.Resume.Lost.TempRows != tc.wantRows {
				t.Errorf("Lost.TempRows = %t, want %t (resume=%+v)", stop.Resume.Lost.TempRows, tc.wantRows, stop.Resume)
			}
		})
	}

	t.Run("failed statement leaves empty temp table clean", func(t *testing.T) {
		h := seed(t)
		opts, err := Parse([]string{mainPath})
		testutil.FailErr(t, "parse", err)
		s, err := openWorkspace(t.Context(), Invocation{
			Args:        []string{mainPath},
			Broker:      h,
			Budget:      h,
			OperationID: "failed-insert",
			AdmitWrite:  admitAll,
		}, opts.Operand, opts.ReadOnly)
		testutil.FailErr(t, "open", err)
		defer func() { _ = s.close(t.Context()) }()
		s.opts = opts
		s.bindings = map[string]any{}

		err = s.script(t.Context(), strings.NewReader("CREATE TEMP TABLE scratch(i INTEGER CHECK(i < 0));\nINSERT INTO scratch SELECT i FROM saved;"))
		if err == nil {
			t.Fatal("expected CHECK constraint failure")
		}
		lost := s.connected.lost(t.Context(), &s.store, false)
		if !lost.TempTables {
			t.Errorf("Lost.TempTables = false, want true")
		}
		if lost.TempRows {
			t.Errorf("Lost.TempRows = true after failed insert, want false")
		}
	})
}

// Rows copied into a temporary table from any table outside the script itself
// (including project graph tables like calls) count as lost rows so resume
// advice tells the caller to read what was already saved first.
func TestTempTableFilledFromGraphCountsAsLostRows(t *testing.T) {
	t.Run("selection_from_calls_half_saved", func(t *testing.T) {
		h := graphHost(t)
		h.facts["calls"] = append(h.facts["calls"], []any{"y", "work", "a.py", int64(5), int64(0), "t", "y", "w", int64(1), "discarded", "python"})
		h.facts["coverage"] = [][]any{{"a.py", "calls", int64(1), int64(2), int64(0)}}
		script := strings.Join([]string{
			"CREATE TEMP TABLE picked AS SELECT caller FROM calls ORDER BY caller;",
			"CREATE TABLE saved(caller TEXT);",
			"INSERT INTO saved SELECT caller FROM picked LIMIT 1;",
			"SELECT * FROM no_such_table;",
		}, "\n")
		res, err := Run(t.Context(), Invocation{
			Args:        []string{mainPath},
			Stdin:       strings.NewReader(script),
			Broker:      h,
			Budget:      h,
			OperationID: "calls-temp-stop",
			AdmitWrite:  admitAll,
		})
		var stop *StatementError
		if !errors.As(err, &stop) || stop.Resume == nil {
			t.Fatalf("expected StatementError with Resume, got %v", err)
		}
		if len(res.Commits) != 2 {
			t.Fatalf("commits = %d, want 2", len(res.Commits))
		}
		if !stop.Resume.Lost.TempTables || !stop.Resume.Lost.TempRows {
			t.Fatalf("Resume.Lost = %+v, want TempTables=true and TempRows=true", stop.Resume.Lost)
		}
		// Even after the source file changes, the saved table retains the
		// committed half while the lost selection is flagged for resume advice.
		h.facts["calls"][0][0] = "z"
		invoke(t, h, "read-saved", 0, "x\n", mainPath, "SELECT caller FROM saved;")
	})

	t.Run("script_literals_only_do_not_count_as_lost_rows", func(t *testing.T) {
		h := graphHost(t)
		script := "CREATE TEMP TABLE lit(i INTEGER);\nINSERT INTO lit VALUES(1);\nSELECT * FROM no_such_table;"
		_, err := Run(t.Context(), Invocation{
			Args:        []string{mainPath},
			Stdin:       strings.NewReader(script),
			Broker:      h,
			Budget:      h,
			OperationID: "lit-temp-stop",
			AdmitWrite:  admitAll,
		})
		var stop *StatementError
		if !errors.As(err, &stop) || stop.Resume == nil {
			t.Fatalf("expected StatementError with Resume, got %v", err)
		}
		if !stop.Resume.Lost.TempTables || stop.Resume.Lost.TempRows {
			t.Fatalf("Resume.Lost = %+v, want TempTables=true and TempRows=false", stop.Resume.Lost)
		}
	})
}

func TestUnfinishedSavepointKeepsOnlyEarlierReceipt(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE work(id INTEGER)")
	run := func() (Result, error) {
		return Run(t.Context(), Invocation{
			Args:        []string{mainPath},
			Stdin:       strings.NewReader("INSERT INTO work VALUES (1);\nSAVEPOINT batch;\nINSERT INTO work VALUES (2);"),
			Broker:      h,
			Budget:      h,
			OperationID: "batch",
			AdmitWrite:  admitAll,
		})
	}
	first, err := run()
	var stop *StatementError
	if Kind(err) != UncommittedTransaction || !errors.As(err, &stop) || stop.At.Line != 3 ||
		stop.Resume == nil || stop.Resume.Line != 2 || stop.Resume.Saved || len(first.Commits) != 1 {
		t.Fatalf("unfinished savepoint: result=%+v stop=%+v err=%v", first, stop, err)
	}
	again, err := run()
	if Kind(err) != AlreadyPublished || len(again.Commits) != 1 || again.Commits[0] != first.Commits[0] {
		t.Fatalf("repeated delivery: result=%+v err=%v, want receipt %+v", again, err, first.Commits)
	}
	invoke(t, h, "check", 0, "1\n", mainPath, "SELECT id FROM work")
}
