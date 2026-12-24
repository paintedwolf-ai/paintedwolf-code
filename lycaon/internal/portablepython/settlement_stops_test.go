package portablepython_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	stopsSession = "session"
	stopsProgram = "changes"
)

// stoppedEngine runs one program that changes two files, and a database when
// mixed, and stops the engine at one of the steps of its settlement.
type stoppedEngine struct {
	mixed     bool
	dir, work string
	door      *countingDiskDoor
	db        stagedDatabase
}

func newStoppedEngine(t *testing.T, mixed bool) *stoppedEngine {
	t.Helper()
	e := &stoppedEngine{mixed: mixed, dir: t.TempDir(), work: t.TempDir()}
	e.door = newCountingDiskDoor(e.work)
	if mixed {
		e.db = newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	}
	return e
}

func (e *stoppedEngine) execute(t *testing.T, id, code string, store *portablepython.SettlementStore, hook func(context.Context, string) error) (*portablepython.ToolResponse, error) {
	t.Helper()
	req := portablepython.ToolRequest{
		ExecutionID: id, CallID: id, SessionID: stopsSession, Actor: "coordinator", View: "primary", Surface: "agent",
		Roots:        []pythondocuments.HostRootConfig{{ID: "default", Dir: e.work}},
		MutationDoor: e.door,
		Settlement:   portablepython.SettlementOptions{ProjectID: "project", Store: store, StepHook: hook},
		RawArgs:      map[string]any{"code": code},
	}
	if e.mixed {
		databases := e.db.databases
		databases.SettlementStore, databases.StepHook = store, hook
		req.Databases.Open = func(context.Context, string) (portablepython.Databases, error) { return databases, nil }
	}
	return newDurablePortablePythonService(t, e.dir).ExecuteTool(t.Context(), req)
}

// change runs the program and stops the engine at its step number stop. From
// then on nothing more is saved. It reports how many steps ran.
func (e *stoppedEngine) change(t *testing.T, stop int) (steps int, name string) {
	t.Helper()
	code := "open('a.bin', 'wb').write(bytes(range(256)))\nopen('b.bin', 'wb').write(b'\\r\\n\\x00')\n"
	if e.mixed {
		code += "import os, sqlite3\ndb = sqlite3.connect(os.environ['db'] + '/" + e.db.databases.Order[0] + "')\ndb.execute('INSERT INTO notes VALUES(1)')\ndb.commit()\n"
	}
	db := settlementtest.Database(t, e.dir)
	resp, err := e.execute(t, stopsProgram, code, portablepython.NewSettlementStore(db), func(_ context.Context, step string) error {
		steps++
		if steps < stop {
			return nil
		}
		if steps == stop {
			name = step
		}
		return errors.Join(errors.New("the engine stopped"), db.Close())
	})
	if steps < stop && (err != nil || !resp.CleanCompletion) {
		t.Fatalf("the program did not finish: %+v %v", resp, err)
	}
	return steps, name
}

// written returns the files that are there, and fails unless each holds
// exactly what the program wrote, written once.
func (e *stoppedEngine) written(t *testing.T) (names []string) {
	t.Helper()
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	for name, want := range map[string]string{"a.bin": string(all), "b.bin": "\r\n\x00"} {
		got, err := os.ReadFile(filepath.Join(e.work, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		testutil.FailErr(t, "read "+name, err)
		if string(got) != want || e.door.count(name) != 1 {
			t.Errorf("%s holds %q after %d writes, want %q after one", name, got, e.door.count(name), want)
		}
		names = append(names, name)
	}
	return names
}

func (e *stoppedEngine) count(t *testing.T, query string) (n int) {
	t.Helper()
	testutil.FailErr(t, query, settlementtest.Database(t, e.dir).QueryRowContext(t.Context(), query).Scan(&n))
	return n
}

// eachStop runs check on an engine that was stopped at each step in turn.
func eachStop(t *testing.T, check func(*testing.T, *stoppedEngine)) {
	for _, mixed := range []bool{false, true} {
		steps, _ := newStoppedEngine(t, mixed).change(t, 1<<30)
		if steps == 0 {
			t.Fatal("the settlement has no steps")
		}
		for stop := 1; stop <= steps; stop++ {
			e := newStoppedEngine(t, mixed)
			_, name := e.change(t, stop)
			t.Run(fmt.Sprintf("mixed=%t/%02d", mixed, stop), func(t *testing.T) {
				t.Logf("stopped at %s", name)
				check(t, e)
			})
		}
	}
}

// Wherever the engine stops, the next program of the chat finds all of the
// earlier program's changes or none of them, and none is made twice. Once the
// database holds its half, the files always follow.
func TestStoppedSettlementArrivesWholeOrNotAtAll(t *testing.T) {
	eachStop(t, func(t *testing.T, e *stoppedEngine) {
		expected := e.count(t, "SELECT count(*) FROM python_settlements") == 1
		if e.mixed {
			expected = queryInt64(t, e.db.committed, "SELECT count(*) FROM notes") == 1
		}
		resp, err := e.execute(t, "next", "pass", nil, nil)
		if err != nil || !resp.CleanCompletion {
			t.Fatalf("next program: %+v %v", resp, err)
		}
		if got := len(e.written(t)); got != 0 && got != 2 || (got == 2) != expected {
			t.Errorf("%d files arrived, want all: %t", got, expected)
		}
		if got := settlementtest.Contents(t, e.dir, stopsProgram); got != 0 {
			t.Errorf("%d file changes kept their content", got)
		}
	})
}

// Deleting a chat ends its unfinished settlement first. Even when the engine
// stops between the two, no file changes any more and no content is kept.
func TestStoppedSettlementEndsWithItsChat(t *testing.T) {
	eachStop(t, func(t *testing.T, e *stoppedEngine) {
		before := e.written(t)
		testutil.FailErr(t, "stop settlements", settlementtest.Open(t, e.dir).Stop(t.Context(), []string{stopsSession}))
		if got := settlementtest.Contents(t, e.dir, stopsProgram); got != 0 {
			t.Errorf("%d file changes kept their content", got)
		}
		resp, err := e.execute(t, "next", "pass", nil, nil)
		if err != nil || !resp.CleanCompletion {
			t.Fatalf("next program: %+v %v", resp, err)
		}
		if after := e.written(t); len(after) != len(before) {
			t.Errorf("files after the end: %v, before: %v", after, before)
		}
		_, err = settlementtest.Database(t, e.dir).ExecContext(t.Context(), "DELETE FROM sessions")
		testutil.FailErr(t, "delete the chat", err)
		if got := e.count(t, "SELECT (SELECT count(*) FROM python_settlements) + (SELECT count(*) FROM python_settlement_steps)"); got != 0 {
			t.Errorf("%d records outlive their chat", got)
		}
	})
}

// A settlement that a call is working on is not cut off when its chat ends.
func TestStopWaitsForRunningSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := settlementtest.Open(t, t.TempDir())
		release, err := store.Acquire(t.Context(), stopsProgram)
		testutil.FailErr(t, "acquire", err)
		dec := portablepython.SettlementDecision{
			ExecutionID: stopsProgram, Scope: portablepython.SettlementScope{SessionID: stopsSession},
			Kind: portablepython.CommitKindFileOnly, Decision: portablepython.DatabaseOverlayPending,
		}
		testutil.FailErr(t, "begin", store.Begin(t.Context(), dec, make([]pythondocuments.StagedFileMutation, 1)))
		stopped := make(chan error, 1)
		go func() { stopped <- store.Stop(t.Context(), []string{stopsSession}) }()
		synctest.Wait()
		if len(stopped) != 0 {
			t.Fatal("stopped a settlement that was still running")
		}
		dec.Decision = portablepython.DatabasePublished
		testutil.FailErr(t, "finish", store.Save(t.Context(), dec))
		release()
		testutil.FailErr(t, "stop", <-stopped)
		got, _, err := store.Load(t.Context(), stopsProgram)
		testutil.FailErr(t, "load", err)
		if got.Decision != portablepython.DatabasePublished {
			t.Fatalf("finished settlement became %s", got.Decision)
		}
	})
}
