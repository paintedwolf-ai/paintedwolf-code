package workers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestImplementerReservesAndReleasesPathsAsRows proves an implementer worker
// inserts and deletes its own path_reservations rows through sqlite3 while
// another worker cannot delete them, the coordinator cannot write them, and the
// retired handoff_* tools stay absent from the implement profile yet callable.
func TestImplementerReservesAndReleasesPathsAsRows(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-rows")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(f.dir, "src"), 0o755))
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
	view := f.h.Sessions.Manager.Catalog.ViewForSessionID(f.ctx, childA.ID)
	if view == nil {
		t.Fatal("session catalog unavailable")
	}
	var checkedImplement bool
	for _, prof := range view.ToolProfiles {
		if prof.ID != "implement" {
			continue
		}
		checkedImplement = true
		for _, toolName := range []string{"handoff_reserve", "handoff_release", "handoff_release_all"} {
			if prof.ToolAllowed(toolName) {
				t.Fatalf("retired tool %q must not be allowed by implement profile", toolName)
			}
		}
	}
	if !checkedImplement {
		t.Fatal("implement profile not found in session catalog")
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

// TestPathReservationCommandReportsBlockedOutcomes proves through the real
// sqlite3 command that mixed inserts report blocked paths while reserving free
// ones with exit status 0, all-free inserts add no notice, and a path taken by
// another worker after the caller's last board read is still reported blocked.
func TestPathReservationCommandReportsBlockedOutcomes(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-blocked-outcomes")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(f.dir, "src"), 0o755))
	f.seed("src/a.go", "package src\n")
	f.seed("src/b.go", "package src\n")
	f.seed("src/c.go", "package src\n")
	f.seed("src/d.go", "package src\n")

	toolContent := func(sessionID, callID string) string {
		t.Helper()
		messages, err := f.h.Store.Transcript.GetMessages(f.ctx, sessionID)
		testutil.FailErr(t, "load worker transcript", err)
		for _, msg := range messages {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
				return msg.ToolResult.Content
			}
		}
		t.Fatalf("missing tool result for call %s in session %s", callID, sessionID)
		return ""
	}
	commandResult := func(sessionID, callID string) (command.ProgramOutcome, string) {
		t.Helper()
		raw := toolContent(sessionID, callID)
		return f.h.SettledCommandOutcome(t, sessionID, raw), raw
	}

	// Worker A reserves src/a.go.
	f.scripts.Push("implementer",
		commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/a.go')"`),
		delivers("complete", "Reserved src/a.go"),
	)
	f.start("worker-a", "implementer", "Reserve src/a.go")
	f.drain()

	jobA := f.worker("worker-a").Rounds[0].JobID

	// Worker B performs:
	// 1. Mixed insert (src/b.go free, src/a.go held by A): exit 0, b.go reserved,
	//    stdout names src/a.go as held by another worker.
	// 2. All-free insert (src/c.go): exit 0, c.go reserved, stdout is empty.
	// 3. Board read before A takes src/d.go.
	mixedCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/b.go'), ('src/a.go')"`)
	freeCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/c.go')"`)
	readBoardCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "SELECT path FROM path_reservations ORDER BY path"`)
	f.scripts.Push("implementer",
		mixedCall,
		freeCall,
		readBoardCall,
		delivers("complete", "Round 1 done"),
	)
	f.start("worker-b", "implementer", "Reserve paths")
	f.drain()

	jobB := f.worker("worker-b").Rounds[0].JobID
	taskB, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobB)
	testutil.FailErr(t, "read task B", err)
	if !found {
		t.Fatal("task B not found")
	}

	mixedOut, mixedRaw := commandResult(taskB.ChildSessionID, mixedCall.ID)
	if mixedOut.Status != 0 {
		t.Fatalf("mixed insert status = %d, want 0 (out=%+v)", mixedOut.Status, mixedOut)
	}
	if strings.TrimSpace(mixedOut.Stdout) != "" || strings.TrimSpace(mixedOut.Stderr) != "" {
		t.Fatalf("mixed insert must not add notice to stdout/stderr: stdout=%q stderr=%q", mixedOut.Stdout, mixedOut.Stderr)
	}
	if strings.Count(mixedRaw, "path_reservations src/a.go: held by another worker; not reserved") != 1 {
		t.Fatalf("mixed insert tool result = %q, want src/a.go named once as held by another worker", mixedRaw)
	}
	if strings.Contains(mixedRaw, "path_reservations src/b.go:") {
		t.Fatalf("mixed insert tool result = %q, must not report free path src/b.go as blocked", mixedRaw)
	}

	freeOut, freeRaw := commandResult(taskB.ChildSessionID, freeCall.ID)
	if freeOut.Status != 0 {
		t.Fatalf("all-free insert status = %d, want 0 (out=%+v)", freeOut.Status, freeOut)
	}
	if strings.TrimSpace(freeOut.Stdout) != "" || strings.Contains(freeRaw, "held by another worker") {
		t.Fatalf("all-free insert stdout=%q raw=%q, want clean", freeOut.Stdout, freeRaw)
	}

	// Verify partial success: b.go and c.go are reserved by B, a.go stays held by A.
	held, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations after mixed insert", err)
	wantHeld := map[string]string{"src/a.go": jobA, "src/b.go": jobB, "src/c.go": jobB}
	if len(held) != len(wantHeld) {
		t.Fatalf("active reservations = %+v, want %v", held, wantHeld)
	}
	for _, r := range held {
		if wantHeld[r.Path] != r.Agent {
			t.Fatalf("reservation %q held by %q, want %q", r.Path, r.Agent, wantHeld[r.Path])
		}
	}

	// Worker A takes src/d.go after Worker B's last look at the board.
	f.scripts.Push("implementer",
		commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/d.go')"`),
		delivers("complete", "Reserved src/d.go"),
	)
	f.run("instruct_worker", map[string]any{"worker": "worker-a", "instructions": "Reserve src/d.go"})
	f.drain()

	heldBeforeStale, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations before stale insert", err)
	var heldD string
	for _, r := range heldBeforeStale {
		if r.Path == "src/d.go" {
			heldD = r.Agent
		}
	}
	if heldD == "" {
		t.Fatalf("expected worker-a to hold src/d.go before worker-b round 2, got %+v (worker-a rounds=%+v)", heldBeforeStale, f.worker("worker-a").Rounds)
	}

	// Worker B tries to reserve src/d.go in its next round and hears it is held by another worker.
	staleInsertCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/d.go')"`)
	f.scripts.Push("implementer",
		staleInsertCall,
		delivers("complete", "Round 2 done"),
	)
	f.run("instruct_worker", map[string]any{"worker": "worker-b", "instructions": "Reserve src/d.go"})
	f.drain()

	staleOut, staleRaw := commandResult(taskB.ChildSessionID, staleInsertCall.ID)
	if staleOut.Status != 0 {
		t.Fatalf("stale-board insert status = %d, want 0 (out=%+v)", staleOut.Status, staleOut)
	}
	if strings.TrimSpace(staleOut.Stdout) != "" {
		t.Fatalf("stale-board insert stdout = %q, want empty", staleOut.Stdout)
	}
	if strings.Count(staleRaw, "path_reservations src/d.go: held by another worker; not reserved") != 1 {
		heldAfterStale, _ := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
		t.Fatalf("stale-board insert tool result = %q, want src/d.go named once as held by another worker (heldBefore=%+v heldAfter=%+v roundsB=%+v)", staleRaw, heldBeforeStale, heldAfterStale, f.worker("worker-b").Rounds)
	}
}

// TestPathReservationCommandReportsNormalizedPathForRelease proves that when a
// worker inserts non-canonical path spellings (./, a//b, a/../b), the insert
// answer names each stored path so a separate DELETE command releases it and
// another worker can reserve it.
func TestPathReservationCommandReportsNormalizedPathForRelease(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-normalized")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(f.dir, "src"), 0o755))
	f.seed("src/a.go", "package src\n")
	f.seed("src/b.go", "package src\n")
	f.seed("src/c.go", "package src\n")

	toolContent := func(sessionID, callID string) string {
		t.Helper()
		messages, err := f.h.Store.Transcript.GetMessages(f.ctx, sessionID)
		testutil.FailErr(t, "load worker transcript", err)
		for _, msg := range messages {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
				return msg.ToolResult.Content
			}
		}
		t.Fatalf("missing tool result for call %s in session %s", callID, sessionID)
		return ""
	}
	commandResult := func(sessionID, callID string) (command.ProgramOutcome, string) {
		t.Helper()
		raw := toolContent(sessionID, callID)
		return f.h.SettledCommandOutcome(t, sessionID, raw), raw
	}

	// Two separate commands in Worker A's round:
	// 1. Reserve with ./, a//b, and a/../b spellings.
	// 2. Release with the normalized stored names returned in Command 1's answer.
	insertCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('./src/a.go'), ('src//b.go'), ('src/sub/../c.go')"`)
	deleteCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "DELETE FROM path_reservations WHERE path IN ('src/a.go', 'src/b.go', 'src/c.go')"`)
	f.scripts.Push("implementer",
		insertCall,
		deleteCall,
		delivers("complete", "Reserved and released normalized paths"),
	)
	f.start("worker-a", "implementer", "Reserve with non-canonical spellings then release")
	f.drain()

	jobA := f.worker("worker-a").Rounds[0].JobID
	taskA, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobA)
	testutil.FailErr(t, "read task A", err)
	if !found {
		t.Fatal("task A not found")
	}
	insertOut, insertRaw := commandResult(taskA.ChildSessionID, insertCall.ID)
	if insertOut.Status != 0 {
		t.Fatalf("normalized insert status = %d, want 0 (out=%+v)", insertOut.Status, insertOut)
	}
	if strings.TrimSpace(insertOut.Stdout) != "" {
		t.Fatalf("normalized insert stdout = %q, want empty", insertOut.Stdout)
	}

	// Verify Command 1's tool result feedback names each stored normalized path.
	var stored []string
	for _, line := range strings.Split(strings.TrimSpace(insertRaw), "\n") {
		line = strings.TrimSpace(line)
		const prefix = "path_reservations "
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		rest := strings.TrimPrefix(line, prefix)
		path, _, ok := strings.Cut(rest, ":")
		if ok && strings.TrimSpace(path) != "" {
			stored = append(stored, strings.TrimSpace(path))
		}
	}
	wantStored := []string{"src/a.go", "src/b.go", "src/c.go"}
	if len(stored) != len(wantStored) || stored[0] != wantStored[0] || stored[1] != wantStored[1] || stored[2] != wantStored[2] {
		t.Fatalf("stored paths parsed from insert result = %v, want %v (raw=%q)", stored, wantStored, insertRaw)
	}

	deleteOut, _ := commandResult(taskA.ChildSessionID, deleteCall.ID)
	if deleteOut.Status != 0 {
		t.Fatalf("release status = %d, want 0 (out=%+v)", deleteOut.Status, deleteOut)
	}

	// Worker B can now reserve all three paths cleanly with no blocked notice.
	claimCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/a.go'), ('src/b.go'), ('src/c.go')"`)
	f.scripts.Push("implementer",
		claimCall,
		delivers("complete", "Claimed released paths"),
	)
	f.start("worker-b", "implementer", "Claim released paths")
	f.drain()

	jobB := f.worker("worker-b").Rounds[0].JobID
	taskB, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobB)
	testutil.FailErr(t, "read task B", err)
	if !found {
		t.Fatal("task B not found")
	}
	claimOut, claimRaw := commandResult(taskB.ChildSessionID, claimCall.ID)
	if claimOut.Status != 0 || strings.TrimSpace(claimOut.Stdout) != "" || strings.Contains(claimRaw, "path_reservations ") {
		t.Fatalf("worker B claim = (status=%d, stdout=%q, raw=%q), want clean", claimOut.Status, claimOut.Stdout, claimRaw)
	}
	held, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations for B", err)
	if len(held) != 3 {
		t.Fatalf("active reservations after B claim = %+v, want 3 held by B", held)
	}
	for _, r := range held {
		if r.Agent != jobB {
			t.Fatalf("reservation %q held by %q, want %q", r.Path, r.Agent, jobB)
		}
	}
}

// TestPathReservationNoticesAcrossSQLiteJSONPipeAndPython proves that blocked
// and normalized outcome notices are reported once in tool-result feedback
// across sqlite3 -json, pipes, and Python without corrupting stdout or stderr.
func TestPathReservationNoticesAcrossSQLiteJSONPipeAndPython(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-all-entries")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(f.dir, "src"), 0o755))
	for _, file := range []string{"src/a.go", "src/b.go", "src/c.go", "src/d.go", "src/e.go", "src/f.go", "src/g.go"} {
		f.seed(file, "package src\n")
	}

	toolContent := func(sessionID, callID string) string {
		t.Helper()
		messages, err := f.h.Store.Transcript.GetMessages(f.ctx, sessionID)
		testutil.FailErr(t, "load worker transcript", err)
		for _, msg := range messages {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
				return msg.ToolResult.Content
			}
		}
		t.Fatalf("missing tool result for call %s in session %s", callID, sessionID)
		return ""
	}

	// Worker A holds src/a.go.
	f.scripts.Push("implementer",
		commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/a.go')"`),
		delivers("complete", "Reserved src/a.go"),
	)
	f.start("worker-a", "implementer", "Reserve src/a.go")
	f.drain()

	jsonCall := commandCall(uuid.NewString(), `sqlite3 -json "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/b.go'), ('src/a.go'), ('./src/c.go'); SELECT path FROM path_reservations ORDER BY path"`)
	pipeCall := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('src/d.go'), ('src/a.go'), ('./src/e.go'); SELECT path FROM path_reservations WHERE path = 'src/d.go'" | wc -l`)
	calls := []api.ToolCall{jsonCall, pipeCall}
	var pyCall api.ToolCall
	hasPython := f.h.Commands.PortablePython() != nil
	if hasPython {
		pyCall = api.ToolCall{
			ID:   uuid.NewString(),
			Name: "python",
			Args: map[string]any{
				"code": "import os, sqlite3\nconn = sqlite3.connect(os.path.join(os.environ['db'], 'records.db'))\nconn.execute(\"INSERT INTO path_reservations(path) VALUES ('src/f.go'), ('src/a.go'), ('./src/g.go')\")\nconn.commit()\nprint('PY_OK')\n",
			},
		}
		calls = append(calls, pyCall)
	}
	calls = append(calls, delivers("complete", "Tested sqlite3 -json, pipe, and python"))
	f.scripts.Push("implementer", calls...)
	f.start("worker-b", "implementer", "Exercise all entry points")
	f.drain()

	jobB := f.worker("worker-b").Rounds[0].JobID
	taskB, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobB)
	testutil.FailErr(t, "read task B", err)
	if !found {
		t.Fatal("task B not found")
	}

	// 1. sqlite3 -json + SELECT: stdout parses cleanly as JSON, feedback names blocked & normalized once.
	jsonRaw := toolContent(taskB.ChildSessionID, jsonCall.ID)
	jsonOut := f.h.SettledCommandOutcome(t, taskB.ChildSessionID, jsonRaw)
	if jsonOut.Status != 0 {
		t.Fatalf("sqlite3 -json status = %d, want 0 (%+v)", jsonOut.Status, jsonOut)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(jsonOut.Stdout), &rows); err != nil {
		t.Fatalf("sqlite3 -json stdout is not valid JSON (%v): %q", err, jsonOut.Stdout)
	}
	if len(rows) != 3 {
		t.Fatalf("sqlite3 -json rows = %+v, want 3", rows)
	}
	if strings.Count(jsonRaw, "path_reservations src/a.go: held by another worker; not reserved") != 1 ||
		strings.Count(jsonRaw, "path_reservations src/c.go: stored under normalized path") != 1 {
		t.Fatalf("sqlite3 -json result missing expected notices once:\n%s", jsonRaw)
	}

	// 2. Pipe: stdout has only the piped count "1", feedback names blocked & normalized once.
	pipeRaw := toolContent(taskB.ChildSessionID, pipeCall.ID)
	pipeOut := f.h.SettledCommandOutcome(t, taskB.ChildSessionID, pipeRaw)
	if pipeOut.Status != 0 {
		t.Fatalf("pipe status = %d, want 0 (%+v)", pipeOut.Status, pipeOut)
	}
	if strings.TrimSpace(pipeOut.Stdout) != "1" {
		t.Fatalf("pipe stdout = %q, want \"1\"", pipeOut.Stdout)
	}
	if strings.Count(pipeRaw, "path_reservations src/a.go: held by another worker; not reserved") != 1 ||
		strings.Count(pipeRaw, "path_reservations src/e.go: stored under normalized path") != 1 {
		t.Fatalf("pipe result missing expected notices once:\n%s", pipeRaw)
	}

	// 3. Python (when staged runtime is present): stdout has only "PY_OK", feedback names blocked & normalized once.
	if hasPython {
		pyRaw := toolContent(taskB.ChildSessionID, pyCall.ID)
		if !strings.Contains(pyRaw, "PY_OK") {
			t.Fatalf("python result missing PY_OK:\n%s", pyRaw)
		}
		if strings.Count(pyRaw, "path_reservations src/a.go: held by another worker; not reserved") != 1 ||
			strings.Count(pyRaw, "path_reservations src/g.go: stored under normalized path") != 1 {
			t.Fatalf("python result missing expected notices once:\n%s", pyRaw)
		}
	}
}

// TestPathReservationLeadingSpaceRoundTripThroughRecordsDB proves that paths
// with leading spaces survive storage, fresh reads through records.db, and
// release by the exact read-back spelling without colliding with the trimmed
// neighbor.
func TestPathReservationLeadingSpaceRoundTripThroughRecordsDB(t *testing.T) {
	f := newWorkerFlow(t, "path-reservations-leading-space")
	f.seed(" foo.go", "package main\n")
	f.seed("foo.go", "package main\n")

	toolContent := func(sessionID, callID string) string {
		t.Helper()
		messages, err := f.h.Store.Transcript.GetMessages(f.ctx, sessionID)
		testutil.FailErr(t, "load worker transcript", err)
		for _, msg := range messages {
			if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
				return msg.ToolResult.Content
			}
		}
		t.Fatalf("missing tool result for call %s in session %s", callID, sessionID)
		return ""
	}
	latestTask := func(worker string) *api.WorkerTask {
		rounds := f.worker(worker).Rounds
		jobID := rounds[len(rounds)-1].JobID
		task, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, jobID)
		testutil.FailErr(t, "read task "+jobID, err)
		if !found {
			t.Fatalf("task %s not found", jobID)
		}
		return task
	}

	// Worker A inserts ' foo.go' and reads it back fresh through records.db.
	insertA := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES (' foo.go')"`)
	readA := commandCall(uuid.NewString(), `sqlite3 -json "$db/records.db" "SELECT path FROM path_reservations ORDER BY path"`)
	f.scripts.Push("implementer", insertA, readA, delivers("complete", "Worker A reserved and read"))
	f.run("task", map[string]any{
		"name":         "worker-a",
		"agent_type":   "implementer",
		"instructions": "Reserve ' foo.go' and read path_reservations",
		"files":        []string{" foo.go"},
	})
	f.drain()

	taskA := latestTask("worker-a")
	readOut := f.h.SettledCommandOutcome(t, taskA.ChildSessionID, toolContent(taskA.ChildSessionID, readA.ID))
	if readOut.Status != 0 {
		t.Fatalf("readA status = %d, want 0 (%+v)", readOut.Status, readOut)
	}
	var readRows []struct {
		Path string `json:"path"`
	}
	testutil.FailErr(t, "decode readA json", json.Unmarshal([]byte(readOut.Stdout), &readRows))
	if len(readRows) != 1 || readRows[0].Path != " foo.go" {
		t.Fatalf("records.db read back %+v, want single row with path %q", readRows, " foo.go")
	}

	// While Worker A holds ' foo.go', neighbor 'foo.go' stays free for Worker B.
	reserveNeighborB := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('foo.go')"`)
	f.scripts.Push("implementer", reserveNeighborB, delivers("complete", "Worker B reserved foo.go"))
	f.run("task", map[string]any{
		"name":         "worker-b",
		"agent_type":   "implementer",
		"instructions": "Reserve neighbor foo.go",
		"files":        []string{"foo.go"},
	})
	f.drain()

	taskB := latestTask("worker-b")
	neighborRaw := toolContent(taskB.ChildSessionID, reserveNeighborB.ID)
	if strings.Contains(neighborRaw, "held by another worker") {
		t.Fatalf("neighbor foo.go was wrongly blocked by ' foo.go': %s", neighborRaw)
	}

	// Worker A deletes using the exact spelling read back from records.db.
	deleteA := commandCall(uuid.NewString(), fmt.Sprintf(`sqlite3 "$db/records.db" "DELETE FROM path_reservations WHERE path = '%s'"`, readRows[0].Path))
	f.scripts.Push("implementer", deleteA, delivers("complete", "Worker A released"))
	f.run("instruct_worker", map[string]any{"worker": "worker-a", "instructions": "Release ' foo.go'"})
	f.drain()

	// Worker B can now reserve ' foo.go' cleanly.
	reserveSpaceB := commandCall(uuid.NewString(), `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES (' foo.go')"`)
	f.scripts.Push("implementer", reserveSpaceB, delivers("complete", "Worker B got ' foo.go'"))
	f.run("instruct_worker", map[string]any{"worker": "worker-b", "instructions": "Reserve ' foo.go'"})
	f.drain()

	spaceRaw := toolContent(taskB.ChildSessionID, reserveSpaceB.ID)
	if strings.Contains(spaceRaw, "held by another worker") {
		t.Fatalf("worker-b could not reserve ' foo.go' after release: %s", spaceRaw)
	}
	held, err := f.h.Boards.Calls.ListActiveReservations(f.ctx, f.sess.ID)
	testutil.FailErr(t, "list active reservations", err)
	gotPaths := map[string]string{}
	for _, r := range held {
		gotPaths[r.Path] = r.Agent
	}
	latestB := latestTask("worker-b")
	if gotPaths[" foo.go"] != latestB.ID || gotPaths["foo.go"] != taskB.ID {
		t.Fatalf("active reservations = %+v, want ' foo.go'=%s and 'foo.go'=%s", gotPaths, latestB.ID, taskB.ID)
	}
}
