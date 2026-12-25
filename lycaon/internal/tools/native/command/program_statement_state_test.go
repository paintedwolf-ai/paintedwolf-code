package command_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestReceiptStatesWhichStatementsBegan covers every kind of statement that
// can hold others or runs no operation: the receipt calls it reached exactly
// when the shell came to it.
func TestReceiptStatesWhichStatementsBegan(t *testing.T) {
	const reached, notStarted = "reached", "not_started"
	for source, want := range map[string]map[string]string{
		"if true; then x=1; else y=2; fi": {
			"if true; then x=1; else y=2; fi": reached, "true": reached, "x=1": reached, "y=2": notStarted,
		},
		"for n in 1 2; do echo one; done; while false; do echo two; done": {
			"for n in 1 2; do echo one; done": reached, "echo one": reached,
			"while false; do echo two; done": reached, "false": reached, "echo two": notStarted,
		},
		"case a in a) x=1;; b) y=2;; esac": {
			"case a in a) x=1;; b) y=2;; esac": reached, "x=1": reached, "y=2": notStarted,
		},
		"false && echo one; true || { echo two; }": {
			"false && echo one": reached, "false": reached, "echo one": notStarted,
			"true || { echo two; }": reached, "{ echo two; }": notStarted, "echo two": notStarted,
		},
		"f() { echo one; }; g() { echo two; }; g": {
			"f() { echo one; }": reached, "echo one": notStarted, "g() { echo two; }": reached, "echo two": reached, "g": reached,
		},
		"{ echo one; } & wait; (exit 0; echo two)": {
			"echo one": reached, "wait": reached, "(exit 0; echo two)": reached, "exit 0": reached, "echo two": notStarted,
		},
	} {
		t.Run(source, func(t *testing.T) {
			f := newProgramFixture(t)
			raw, err := f.call(t, t.Context(), source)
			testutil.FailErr(t, "call", err)
			rows, err := f.Database.QueryContext(t.Context(), "SELECT start_byte, end_byte, state FROM invocation_program_nodes WHERE program_id=?", decodeOutcome(t, raw).ProgramID)
			testutil.FailErr(t, "read the statements", err)
			defer func() { _ = rows.Close() }()
			got := map[string]string{}
			for rows.Next() {
				var start, end int
				var state string
				testutil.FailErr(t, "read a statement", rows.Scan(&start, &end, &state))
				got[source[start:end]] = state
			}
			testutil.FailErr(t, "read every statement", rows.Err())
			for text, state := range want {
				if got[text] != state {
					t.Errorf("%q is %q, want %q (all: %v)", text, got[text], state, got)
				}
			}
		})
	}
}
