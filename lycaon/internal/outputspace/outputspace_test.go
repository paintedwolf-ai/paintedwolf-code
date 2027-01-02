package outputspace_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

const session = "session"

var (
	limits = outputspace.Limits{Total: 100, Result: 25, Start: 10}
	start  = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
)

type chat struct {
	database *db.Store
	steps    int
}

func newChat(t *testing.T) *chat {
	t.Helper()
	c := &chat{database: testdbfixture.Open(t, "space.db")}
	testdbseed.InsertSession(t, c.database, session, testdbseed.DefaultProjectID)
	return c
}

func (c *chat) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := c.database.ExecContext(t.Context(), query, args...)
	testutil.FailErr(t, "write chat rows", err)
}

// step begins a model step at a second after start.
func (c *chat) step(t *testing.T, second int) {
	t.Helper()
	c.steps++
	id, now := fmt.Sprintf("step-%d", c.steps), start.Add(time.Duration(second)*time.Second).Format(time.RFC3339Nano)
	c.exec(t, `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, id, session, c.steps, now)
	c.exec(t, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
		VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`, id, id, session, c.steps, c.steps, now)
}

// keep records a settled program with one text.
func (c *chat) keep(t *testing.T, id, createdAt string, bytes int) {
	t.Helper()
	c.exec(t, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES (?, ?, ?, ?, 'command', 'c', 'a', 'o', 'read_only', 'reversible', 'result', 'none', 'completed', ?)`, id, testdbseed.DefaultProjectID, session, id, createdAt)
	c.exec(t, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at, settled_at)
		VALUES (?, ?, ?, 1, 'd', 'u', 's', 'r', 1, 'p', 1, 'completed', ?, ?)`, id, id, id, createdAt, createdAt)
	c.exec(t, `INSERT INTO invocation_program_outputs (id, program_id, stream, reference, retention_claim_id, initiating_claim_id, blob_json, complete, redacted, mappings_json, created_at, state, retained_bytes)
		VALUES (?, ?, 'stdout', ?, ?, ?, '{}', 1, 0, '[]', ?, 'present', ?)`, id, id, id, id, id, createdAt, bytes)
}

func (c *chat) states(t *testing.T) string {
	t.Helper()
	var states string
	testutil.FailErr(t, "read states", c.database.QueryRowContext(t.Context(), `SELECT group_concat(id||' '||state||' '||retained_bytes, ', ') FROM (SELECT * FROM invocation_program_outputs ORDER BY id)`).Scan(&states))
	return states
}

func (c *chat) open(t *testing.T, remove outputspace.Remover) *outputspace.Space {
	t.Helper()
	space := outputspace.New(c.database, session, limits)
	testutil.FailErr(t, "connect space", space.Connect(t.Context(), remove))
	return space
}

func at(second int) string {
	return start.Add(time.Duration(second) * time.Second).Format(time.RFC3339Nano)
}

func noRemoval(context.Context, string) error { return errors.New("nothing may be removed") }

func TestLongestKeptTextMakesRoomFirst(t *testing.T) {
	c := newChat(t)
	// The same second in the two spellings that rows carry.
	c.keep(t, "b", start.Add(500*time.Millisecond).Format("2006-01-02T15:04:05.000000000Z"), 30)
	c.keep(t, "a", start.Add(700*time.Millisecond).Format(time.RFC3339Nano), 30)
	c.keep(t, "c", at(2), 20)
	c.step(t, 5)
	c.step(t, 6)
	var removed []string
	space := c.open(t, func(_ context.Context, id string) error {
		removed = append(removed, id)
		return nil
	})
	reservation := space.NewKeptHold()
	testutil.FailErr(t, "reserve text", reservation.ReserveText(t.Context(), 40))
	if got, want := c.states(t), "a present 30, b released 0, c present 20"; got != want || !slices.Equal(removed, []string{"b"}) {
		t.Fatalf("states %s after removing %v; want %s", got, removed, want)
	}
	c.keep(t, "d", at(7), 40)
	reservation.Close()
	working := space.NewRunningHold()
	defer working.Close()
	testutil.FailErr(t, "reserve working files", working.ReserveRunning(t.Context(), 20))
	if got, want := c.states(t), "a released 0, b released 0, c present 20, d present 40"; got != want {
		t.Fatalf("states %s; want %s", got, want)
	}
}

func TestLastTwoStepsAreNeverGivenUp(t *testing.T) {
	c := newChat(t)
	c.step(t, 1)
	c.keep(t, "before", at(2), 40)
	c.step(t, 3)
	c.keep(t, "last", at(4), 40)
	space := c.open(t, noRemoval)
	err := space.NewKeptHold().ReserveText(t.Context(), 11)
	var full *outputspace.LimitError
	if !errors.As(err, &full) || full.Maximum != limits.Total-limits.Start || full.Observed != 91 {
		t.Fatalf("text without room: %v", err)
	}
	// The next command still starts.
	entry := space.NewKeptHold()
	defer entry.Close()
	testutil.FailErr(t, "reserve entry", entry.ReserveEntry(t.Context(), 11))
	if got, want := c.states(t), "before present 40, last present 40"; got != want {
		t.Fatalf("states %s; want %s", got, want)
	}
}

func TestNothingIsGivenUpInVain(t *testing.T) {
	c := newChat(t)
	c.keep(t, "old", at(0), 30)
	c.step(t, 1)
	c.keep(t, "before", at(2), 60)
	c.step(t, 3)
	space := c.open(t, noRemoval)
	if err := space.NewKeptHold().ReserveText(t.Context(), 31); err == nil {
		t.Fatal("reserved more than giving up all would free")
	}
	if got, want := c.states(t), "before present 60, old present 30"; got != want {
		t.Fatalf("states %s; want %s", got, want)
	}
}

func TestUnpublishedAndRunningTextStays(t *testing.T) {
	c := newChat(t)
	c.keep(t, "running", at(0), 40)
	c.exec(t, `UPDATE invocation_programs SET state='running', settled_at=NULL WHERE id='running'`)
	c.keep(t, "unpublished", at(0), 40)
	c.exec(t, `INSERT INTO invocation_program_publications (program_id, session_id) VALUES ('unpublished', ?)`, session)
	c.step(t, 1)
	c.step(t, 2)
	space := c.open(t, noRemoval)
	if err := space.NewKeptHold().ReserveText(t.Context(), 20); err == nil {
		t.Fatal("gave up text that is still needed")
	}
}

func TestInterruptedReleaseIsFinishedAtTheNextStart(t *testing.T) {
	c := newChat(t)
	c.keep(t, "old", at(0), 80)
	c.step(t, 1)
	c.step(t, 2)
	stuck := c.open(t, noRemoval)
	if err := stuck.NewKeptHold().ReserveText(t.Context(), 20); err == nil {
		t.Fatal("counted room whose files are still there")
	}
	if got, want := c.states(t), "old releasing 80"; got != want {
		t.Fatalf("states %s; want %s", got, want)
	}
	space := c.open(t, func(context.Context, string) error { return nil })
	if got, want := c.states(t), "old released 0"; got != want {
		t.Fatalf("states %s; want %s", got, want)
	}
	kept := space.NewKeptHold()
	defer kept.Close()
	testutil.FailErr(t, "use the room", kept.ReserveText(t.Context(), 90))
	released, err := space.Released(t.Context(), "old", "", "stdout")
	testutil.FailErr(t, "ask for released text", err)
	never, err := space.Released(t.Context(), "other", "", "stdout")
	testutil.FailErr(t, "ask for unknown text", err)
	if !released || never {
		t.Fatalf("released=%t unknown=%t", released, never)
	}
}

func TestRunningProgramsLeaveRoomForTheLargestText(t *testing.T) {
	space := newChat(t).open(t, noRemoval)
	most := limits.Total - limits.Result - limits.Start
	reservation := space.NewRunningHold()
	testutil.FailErr(t, "reserve working files", reservation.ReserveRunning(t.Context(), most))
	if err := space.NewRunningHold().ReserveRunning(t.Context(), 1); err == nil {
		t.Fatal("working files took the room of the result")
	}
	result := space.NewKeptHold()
	testutil.FailErr(t, "reserve largest text beside running programs", result.ReserveText(t.Context(), limits.Result))
	result.Close()
	reservation.Close()
	reservation.Close()
	again := space.NewRunningHold()
	defer again.Close()
	testutil.FailErr(t, "reserve released room", again.ReserveRunning(t.Context(), most))
}

func TestNilDatabaseSpaceReportsNothingReleased(t *testing.T) {
	space := outputspace.New(nil, "s1", limits)
	released, err := space.Released(t.Context(), "old", "", "stdout")
	testutil.FailErr(t, "nil database released check", err)
	if released {
		t.Fatal("nil database reported output released")
	}
}

func TestFailedReleaseIsRetriedBeforeEvictingNewerOutput(t *testing.T) {
	c := newChat(t)
	c.keep(t, "old", start.Add(1*time.Second).Format(time.RFC3339Nano), 50)
	c.keep(t, "newer", start.Add(2*time.Second).Format(time.RFC3339Nano), 30)
	c.step(t, 3)
	c.step(t, 4)

	failOnce := true
	var removed []string
	space := c.open(t, func(_ context.Context, id string) error {
		removed = append(removed, id)
		if id == "old" && failOnce {
			failOnce = false
			return errors.New("temporary disk error")
		}
		return nil
	})

	if err := space.NewKeptHold().ReserveText(t.Context(), 50); err == nil {
		t.Fatal("first request succeeded while deletion of old output failed")
	}
	if got, want := c.states(t), "newer present 30, old releasing 50"; got != want {
		t.Fatalf("after failed release: states %s; want %s", got, want)
	}

	reservation := space.NewKeptHold()
	testutil.FailErr(t, "second request retries failed release", reservation.ReserveText(t.Context(), 50))
	reservation.Close()
	if got, want := c.states(t), "newer present 30, old released 0"; got != want {
		t.Fatalf("after retry: states %s; want %s", got, want)
	}
	if !slices.Equal(removed, []string{"old", "old"}) {
		t.Fatalf("removed = %v, want [old old] (newer must not be evicted)", removed)
	}
}

func TestAbandonedPublicationOutputAgesWhileLiveAndStagedStay(t *testing.T) {
	c := newChat(t)
	c.keep(t, "live", at(0), 30)
	c.exec(t, `INSERT INTO invocation_program_publications (program_id, session_id, state) VALUES ('live', ?, 'preparing')`, session)
	c.keep(t, "staged", at(0), 30)
	c.exec(t, `INSERT INTO invocation_program_publications (program_id, session_id, state, intent_json, intent_digest) VALUES ('staged', ?, 'staged', '{}', ?)`, session, strings.Repeat("a", 64))
	c.keep(t, "abandoned", at(0), 30)
	c.exec(t, `INSERT INTO invocation_program_publications (program_id, session_id, state) VALUES ('abandoned', ?, 'abandoned')`, session)
	c.step(t, 1)
	c.step(t, 2)

	var removed []string
	space := c.open(t, func(_ context.Context, id string) error {
		removed = append(removed, id)
		return nil
	})
	reservation := space.NewKeptHold()
	testutil.FailErr(t, "abandoned publication output should age out", reservation.ReserveText(t.Context(), 30))
	reservation.Close()
	if !slices.Equal(removed, []string{"abandoned"}) {
		t.Fatalf("removed = %v, want [abandoned]", removed)
	}
	if err := space.NewKeptHold().ReserveText(t.Context(), 45); err == nil {
		t.Fatal("evicted live or staged publication output")
	}
}

func TestReserveFreeNeverDeletesKeptOutput(t *testing.T) {
	c := newChat(t)
	c.keep(t, "old", at(0), 60)
	c.step(t, 1)
	c.step(t, 2)

	var removed []string
	space := c.open(t, func(_ context.Context, id string) error {
		removed = append(removed, id)
		return nil
	})

	// Total=100, Start=10 -> text ceiling is 90, entry ceiling is 100, kept is 60.
	text := space.NewKeptHold()
	testutil.FailErr(t, "free text within remaining room", text.ReserveFreeText(t.Context(), 30))
	text.Close()

	entry := space.NewKeptHold()
	testutil.FailErr(t, "free entry within remaining room", entry.ReserveFreeEntry(t.Context(), 40))
	entry.Close()

	running := space.NewRunningHold()
	testutil.FailErr(t, "free running within remaining room", running.ReserveFreeRunning(t.Context(), 40))
	running.Close()

	var limit *outputspace.LimitError
	if err := space.NewKeptHold().ReserveFreeText(t.Context(), 31); !errors.As(err, &limit) {
		t.Fatalf("ReserveFreeText beyond free room = %v; want *LimitError", err)
	}
	if err := space.NewKeptHold().ReserveFreeEntry(t.Context(), 41); !errors.As(err, &limit) {
		t.Fatalf("ReserveFreeEntry beyond free room = %v; want *LimitError", err)
	}
	if err := space.NewRunningHold().ReserveFreeRunning(t.Context(), 41); !errors.As(err, &limit) {
		t.Fatalf("ReserveFreeRunning beyond free room = %v; want *LimitError", err)
	}
	if len(removed) != 0 {
		t.Fatalf("ReserveFree deleted outputs: %v", removed)
	}
	if got, want := c.states(t), "old present 60"; got != want {
		t.Fatalf("states after ReserveFree = %s; want %s", got, want)
	}
}

func TestHoldSettleCountsTextOnceUnderConcurrentRequester(t *testing.T) {
	// Total=100, Start=10 -> text ceiling=90.
	// Older kept output (30) + Program 1's new text (30) + Program 2's request (30) = 90 (just fits).
	// If Program 2 ever saw both Program 1's committed row (30) and its reservation (30),
	// the total would be 120 > 90 and "old" would be evicted.
	for _, holdPoint := range []string{"before_commit", "after_commit"} {
		t.Run(holdPoint, func(t *testing.T) {
			c := newChat(t)
			c.keep(t, "old", at(0), 30)
			c.step(t, 1)
			c.step(t, 2)

			var removed []string
			space := c.open(t, func(_ context.Context, id string) error {
				removed = append(removed, id)
				return nil
			})

			hold := space.NewKeptHold()
			testutil.FailErr(t, "reserve part 1", hold.ReserveEntry(t.Context(), 10))
			testutil.FailErr(t, "reserve part 2", hold.ReserveText(t.Context(), 20))

			reached := make(chan struct{})
			releaseHold := make(chan struct{})
			settleDone := make(chan error, 1)
			go func() {
				settleDone <- hold.Settle(func() error {
					if holdPoint == "before_commit" {
						close(reached)
						<-releaseHold
					}
					c.keep(t, "new", at(3), 30)
					if holdPoint == "after_commit" {
						close(reached)
						<-releaseHold
					}
					return nil
				})
			}()

			<-reached
			reqDone := make(chan error, 1)
			next := space.NewKeptHold()
			go func() {
				reqDone <- next.ReserveText(t.Context(), 30)
			}()

			// Let Program 2 attempt to acquire Space.mu while Program 1 is held,
			// then release Program 1 so Settle finishes.
			close(releaseHold)
			testutil.FailErr(t, "settle program 1", <-settleDone)
			testutil.FailErr(t, "program 2 reserve text", <-reqDone)
			next.Close()

			if len(removed) != 0 {
				t.Fatalf("evicted older output that still fit: removed=%v", removed)
			}
			if got, want := c.states(t), "new present 30, old present 30"; got != want {
				t.Fatalf("states = %s; want %s", got, want)
			}
		})
	}

	t.Run("failed_commit_keeps_reservation_and_close_releases_all_parts", func(t *testing.T) {
		c := newChat(t)
		c.keep(t, "old", at(0), 60)
		c.step(t, 1)
		c.step(t, 2)

		space := c.open(t, func(_ context.Context, _ string) error { return nil })
		hold := space.NewKeptHold()
		testutil.FailErr(t, "reserve part 1", hold.ReserveEntry(t.Context(), 10))
		testutil.FailErr(t, "reserve part 2", hold.ReserveText(t.Context(), 20))

		boom := errors.New("commit failed")
		if err := hold.Settle(func() error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("Settle err = %v, want %v", err, boom)
		}
		var limit *outputspace.LimitError
		if err := space.NewKeptHold().ReserveFreeText(t.Context(), 1); !errors.As(err, &limit) {
			t.Fatalf("reservation lost after failed Settle: err = %v", err)
		}
		hold.Close()
		reservation := space.NewKeptHold()
		testutil.FailErr(t, "all 30 bytes available after Close", reservation.ReserveFreeText(t.Context(), 30))
		reservation.Close()
	})
}
