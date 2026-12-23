package shell

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestCommandSharesOneDeadline observes the time each statement is offered. A
// command's statements draw on one allowance; a program's each get their own.
func TestCommandSharesOneDeadline(t *testing.T) {
	h := fixtureHost(t)
	var offered []time.Duration
	clock := func(limit time.Duration) (<-chan time.Time, func()) {
		offered = append(offered, limit)
		return make(chan time.Time), func() {}
	}
	_, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}, Stdin: strings.NewReader("SELECT 1; SELECT 2; SELECT 3;"), DeadlineAfter: clock})
	testutil.FailErr(t, "run", err)
	if len(offered) != 3 || offered[0] != sqlconn.StatementDeadline || offered[1] >= offered[0] || offered[2] >= offered[1] {
		t.Fatalf("command statements were offered %v", offered)
	}
	offered = nil
	reader, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}, DeadlineAfter: clock})
	testutil.FailErr(t, "open reader", err)
	for range 3 {
		cursor, err := reader.Execute("SELECT 1", Parameters{})
		testutil.FailErr(t, "execute", err)
		testutil.FailErr(t, "close cursor", cursor.Close())
	}
	testutil.FailErr(t, "close reader", reader.Close())
	if len(offered) != 3 || slices.Min(offered) != sqlconn.StatementDeadline {
		t.Fatalf("program statements were offered %v", offered)
	}
}

func TestDotCommandArguments(t *testing.T) {
	h := fixtureHost(t)
	run := func(script string) (string, error) {
		var out bytes.Buffer
		_, err := Run(context.Background(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}, Stdin: strings.NewReader(script), Stdout: &out})
		return out.String(), err
	}
	for script, want := range map[string]string{
		".separator \"\\t\"\nSELECT 1,2;":                               "1\t2\n",
		".separator ' | '\nSELECT 1,2;":                                 "1 | 2\n",
		".separator '\\t'\nSELECT 1,2;":                                 "1\\t2\n",
		".separator \"\\054\\\"\"\nSELECT 1,2;":                         "1,\"2\n",
		".nullvalue \"not known\"\nSELECT NULL;":                        "not known\n",
		".nullvalue ''\nSELECT NULL;":                                   "\n",
		".parameter set :x -5\nSELECT :x,typeof(:x);":                   "-5|integer\n",
		".parameter set :x +5\nSELECT :x,typeof(:x);":                   "5|integer\n",
		".parameter set :x -2.5\nSELECT :x,typeof(:x);":                 "-2.5|real\n",
		".parameter set :x -9223372036854775808\nSELECT :x,typeof(:x);": "-9223372036854775808|integer\n",
		".parameter set :x 'it''s two'\nSELECT :x,typeof(:x);":          "it's two|text\n",
		".parameter set :x NULL\nSELECT typeof(:x);":                    "null\n",
	} {
		if got, err := run(script); err != nil || got != want {
			t.Errorf("%q wrote %q, want %q: %v", script, got, want, err)
		}
	}
	for _, script := range []string{
		".separator \"open\nSELECT 1;", ".parameter set :x -'5'\nSELECT 1;", ".parameter set :x 1+1\nSELECT 1;",
		".parameter set :x -abs\nSELECT 1;", ".parameter set :x 5x\nSELECT 1;", ".separator a b\nSELECT 1;",
	} {
		var stopped *StatementError
		if got, err := run(script); !errors.As(err, &stopped) || got != "" {
			t.Errorf("%q wrote %q: %v", script, got, err)
		}
	}
}
