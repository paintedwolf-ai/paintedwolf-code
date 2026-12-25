package workers

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// TestImplementerReservesAndReleasesPathsAsRows proves an implementer worker
// inserts and deletes its own path_reservations rows through sqlite3 while
// another worker cannot delete them, the coordinator cannot write them, and the
// retired handoff_* tools stay absent from the implement profile yet callable.
func TestImplementerReservesAndReleasesPathsAsRows(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-rows")
	f.seed("src/a.go", "package src\n")
	f.seed("src/b.go", "package src\n")

	insertSQL := func(path string) string {
		return `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('` + path + `')"`
	}
	deleteSQL := func(path string) string {
		return `sqlite3 "$db/records.db" "DELETE FROM path_reservations WHERE path = '` + path + `'"`
	}

	// Worker A reserves src/a.go and src/b.go, then releases src/b.go.
	f.scripts.Push("implementer",
		commandCall(uuid.NewString(), insertSQL("src/a.go")),
		commandCall(uuid.NewString(), insertSQL("src/b.go")),
		commandCall(uuid.NewString(), deleteSQL("src/b.go")),
		delivers("complete", "Reserved src/a.go"),
	)
	f.start("worker-a", "implementer", "Reserve src/a.go")
	f.drain()

	jobA := f.worker("worker-a").Rounds[0].JobID
	taskA, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobA)
	testutil.FailErr(t, "read task A", err)
	if !found {
		t.Fatal("task A not found")
	}

	// Verify active reservations on the coordinator session plane: only src/a.go remains.
	held, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations", err)
	if len(held) != 1 || held[0].Path != "src/a.go" || held[0].Agent != jobA {
		t.Fatalf("active reservations = %+v, want [{Path: src/a.go, Agent: %s}]", held, jobA)
	}

	// Verify the reader for worker A knows it can write path_reservations, while coordinator cannot.
	childA, err := f.h.Store.Sessions.Get(f.ctx, taskA.ChildSessionID)
	testutil.FailErr(t, "load child A", err)
	hostA, err := f.h.Sessions.Manager.ReaderFacts.HostFacts(f.ctx, childA)
	testutil.FailErr(t, "host facts A", err)
	readerA, err := prompts.NewReader(hostA, prompts.TurnProjection{ProfileID: "implement", Declared: true, Offered: []string{"command"}})
	testutil.FailErr(t, "reader A", err)
	if !readerA.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormInsert, "path") ||
		!readerA.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormDelete) {
		t.Fatal("implementer reader must be able to insert and delete path_reservations")
	}

	// Worker B tries to delete worker A's reservation and must leave src/a.go intact.
	f.scripts.Push("implementer",
		commandCall(uuid.NewString(), deleteSQL("src/a.go")),
		delivers("complete", "Checked reservations"),
	)
	f.start("worker-b", "implementer", "Check reservations")
	f.drain()

	heldAfterB, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations after B", err)
	if len(heldAfterB) != 1 || heldAfterB[0].Path != "src/a.go" || heldAfterB[0].Agent != jobA {
		t.Fatalf("worker B altered worker A's reservation: %+v", heldAfterB)
	}

	// Coordinator cannot insert into path_reservations.
	if out := coordinatorReads(t, f.h, f.scripts, f.sess.ID, insertSQL("src/b.go")); out.Status == 0 {
		t.Fatalf("coordinator unexpectedly wrote path_reservations: %+v", out)
	}

	// Retired handoff_* tools remain absent from implement prompt surface yet callable with released behavior.
	policy := f.h.Sessions.Manager.Coordinator.Guards.Policy()
	for _, meta := range policy.ListForPrompt(f.ctx, childA, "implement") {
		if meta.Name == "handoff_reserve" || meta.Name == "handoff_release" || meta.Name == "handoff_release_all" {
			t.Fatalf("retired tool %q must not appear in implement profile", meta.Name)
		}
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:        childA.ID,
			ParentSessionID:  f.sess.ID,
			HandoffSessionID: f.sess.ID,
			HandoffAgentID:   jobA,
			WorkerJobID:      jobA,
		},
	}
	resOut, err := f.h.ToolRegistry.Run(f.ctx, "handoff_reserve", map[string]any{"paths": []string{"src/b.go"}}, tc)
	testutil.FailErr(t, "retired handoff_reserve remains callable", err)
	if !strings.Contains(resOut, "src/b.go") {
		t.Fatalf("handoff_reserve output = %q, want src/b.go", resOut)
	}
	_, err = f.h.ToolRegistry.Run(f.ctx, "handoff_release_all", map[string]any{}, tc)
	testutil.FailErr(t, "retired handoff_release_all remains callable", err)
	heldFinal, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations after release_all", err)
	if len(heldFinal) != 0 {
		t.Fatalf("expected all reservations released, got %+v", heldFinal)
	}
}
