package recovery

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	hostexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// storeDump is every row of every table keyed by its primary key, read
// without production code.
type storeDump map[string]map[string]string

func dumpStore(t *testing.T, path string) storeDump {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	testutil.FailErr(t, "open store dump", err)
	defer func() { _ = database.Close() }()
	dump := storeDump{}
	for _, table := range storeTables(t, database) {
		// Index segments are checked by integrity_check, not compared.
		if ftsShadow.MatchString(table) {
			continue
		}
		dump[table] = tableRows(t, database, table)
	}
	return dump
}

func storeTables(t *testing.T, database *sql.DB) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT name FROM sqlite_schema WHERE type = 'table' AND sql NOT LIKE 'CREATE VIRTUAL%' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	testutil.FailErr(t, "list tables", err)
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan table", rows.Scan(&name))
		tables = append(tables, name)
	}
	testutil.FailErr(t, "finish tables", rows.Err())
	return tables
}

func primaryKey(t *testing.T, database *sql.DB, table string) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, table)
	testutil.FailErr(t, "primary key "+table, err)
	defer func() { _ = rows.Close() }()
	var key []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan key "+table, rows.Scan(&name))
		key = append(key, name)
	}
	testutil.FailErr(t, "finish key "+table, rows.Err())
	return key
}

func tableRows(t *testing.T, database *sql.DB, table string) map[string]string {
	t.Helper()
	key := primaryKey(t, database, table)
	rows, err := database.QueryContext(t.Context(), `SELECT * FROM "`+table+`"`)
	testutil.FailErr(t, "read "+table, err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	testutil.FailErr(t, "columns "+table, err)
	out := map[string]string{}
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		testutil.FailErr(t, "scan "+table, rows.Scan(targets...))
		row := map[string]any{}
		for i, column := range columns {
			if raw, ok := values[i].([]byte); ok {
				values[i] = string(raw)
			}
			row[column] = values[i]
		}
		encoded, err := json.Marshal(row)
		testutil.FailErr(t, "encode "+table, err)
		id := string(encoded)
		if len(key) > 0 {
			keyed := make([]any, len(key))
			for i, column := range key {
				keyed[i] = row[column]
			}
			raw, err := json.Marshal(keyed)
			testutil.FailErr(t, "encode key "+table, err)
			id = string(raw)
		}
		out[id] = string(encoded)
	}
	testutil.FailErr(t, "finish "+table, rows.Err())
	return out
}

func diffDumps(before, after storeDump) []string {
	var out []string
	for _, table := range slices.Sorted(maps.Keys(before)) {
		for _, key := range slices.Sorted(maps.Keys(before[table])) {
			if row, ok := after[table][key]; !ok {
				out = append(out, "- "+table+" "+before[table][key])
			} else if row != before[table][key] {
				out = append(out, "~ "+table+" "+before[table][key]+" -> "+row)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(after[table])) {
			if _, ok := before[table][key]; !ok {
				out = append(out, "+ "+table+" "+after[table][key])
			}
		}
	}
	return out
}

// reclaimedTables hold rows that recovery or delivery may remove after a
// crash: each removal is the row's purpose being fulfilled.
var reclaimedTables = map[string]string{
	"event_outbox":                         "a settled event leaves the outbox; settlement is checked separately",
	"invocation_program_publication_pages": "staged publication pages are removed once recovery commits the publication's provenance targets",
	"llm_cost_totals":                      "an aggregate keyed by call status: settling an abandoned call moves its count and drops the empty bucket",
	"watch_wake_work":                      "every restored watch looks again after a start, so the changes noted for it are dropped",
}

// bootVolatile are the rows every boot rewrites.
var bootVolatile = map[string]string{
	"store_meta":      "store_revision counts boots",
	"watch_wake_work": "the start's own changes, until the watches have looked",
}

// crashRun is one store a child turn left behind, read before and after the
// two boots.
type crashRun struct {
	crashed, boot1, boot2 storeDump
	prompt                []promptLine
	recovered             []string
}

var settledEntry = regexp.MustCompile(`msg="startup recovery settled" entry=(\S+)`)

// readCrashRun reads what the boot child wrote for the store on dir.
func readCrashRun(t *testing.T, dir string, boot crashChild) crashRun {
	t.Helper()
	if boot.code != 0 {
		t.Fatalf("boot child exited %d\n%s", boot.code, boot.output)
	}
	var run crashRun
	readCrashJSON(t, filepath.Join(dir, crashKilled), &run.crashed)
	readCrashJSON(t, filepath.Join(dir, crashBoot1), &run.boot1)
	readCrashJSON(t, filepath.Join(dir, crashBoot2), &run.boot2)
	readCrashJSON(t, filepath.Join(dir, crashPrompt), &run.prompt)
	for _, match := range settledEntry.FindAllStringSubmatch(boot.output, -1) {
		run.recovered = append(run.recovered, match[1])
	}
	requireStoreIntegrity(t, filepath.Join(dir, crashStore))
	return run
}

// crashPoint is one commit point's kill and the two boots after it.
type crashPoint struct {
	dir        string
	kill, boot crashChild
	err        error
}

// killAndBoot runs every point's child processes, a bounded number at once;
// each point's checks run afterwards in its own subtest.
func killAndBoot(t *testing.T, points []string, storeTemplate []byte) []crashPoint {
	t.Helper()
	runs := make([]crashPoint, len(points))
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, point := range points {
		runs[i].dir = t.TempDir()
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			run := &runs[i]
			if err := wiring.WriteDatabaseBaseline(filepath.Join(run.dir, crashStore), storeTemplate); err != nil {
				run.err = fmt.Errorf("copy empty store template: %w", err)
				return
			}
			if run.kill, run.err = runCrashChild("turn", run.dir, point); run.err != nil || run.kill.code != crashExit {
				return
			}
			run.boot, run.err = runCrashChild("boot", run.dir, "")
		})
	}
	wg.Wait()
	return runs
}

func requireStoreIntegrity(t *testing.T, path string) {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	testutil.FailErr(t, "open store for integrity", err)
	defer func() { _ = database.Close() }()
	var verdict string
	testutil.FailErr(t, "integrity check", database.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&verdict))
	if verdict != "ok" {
		t.Fatalf("integrity check: %s", verdict)
	}
	rows, err := database.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
	testutil.FailErr(t, "foreign key check", err)
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		t.Fatal("foreign key check found a dangling reference")
	}
	testutil.FailErr(t, "finish foreign key check", rows.Err())
}

func rowsOf(t *testing.T, dump storeDump, table string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range dump[table] {
		var row map[string]any
		testutil.FailErr(t, "decode "+table, json.Unmarshal([]byte(raw), &row))
		out = append(out, row)
	}
	return out
}

func crashNotes(t *testing.T, dump storeDump) map[string]string {
	t.Helper()
	notes := map[string]string{}
	for _, msg := range rowsOf(t, dump, "messages") {
		if msg["kind"] == string(wire.MessageKindAgentNote) {
			notes[msg["id"].(string)] = msg["content"].(string)
		}
	}
	return notes
}

// checkCallsHaveResults holds a store to the rule that the model sees every call
// that ended: its own call is left out of the history while it has no result.
func checkCallsHaveResults(t *testing.T, dump storeDump) {
	t.Helper()
	type call struct{ session, id any }
	shown := map[call]bool{}
	withdrawn := map[any]bool{}
	for _, msg := range rowsOf(t, dump, "messages") {
		shown[call{msg["session_id"], msg["tool_result_call_id"]}] = true
		withdrawn[msg["id"]] = msg["draft_status"] == string(wire.DraftStatusWithdrawn) || msg["draft_status"] == string(wire.DraftStatusRejected)
	}
	for _, receipt := range rowsOf(t, dump, "invocation_receipts") {
		if receipt["status"] == string(wire.InvocationStatusRunning) || withdrawn[receipt["assistant_message_id"]] {
			continue
		}
		if !shown[call{receipt["session_id"], receipt["tool_call_id"]}] {
			t.Errorf("the %v call %v is %v and has no result", receipt["tool_name"], receipt["tool_call_id"], receipt["status"])
		}
	}
}

// checkCrashRun holds a crashed store to P1 against the uninterrupted reference.
func checkCrashRun(t *testing.T, run, reference crashRun) {
	t.Helper()
	orphan := unpublishedCrashRows(t, run.crashed)
	// The prompt that runs again can publish the same content anew.
	left1, left2 := unpublishedRows(t, run.boot1), unpublishedRows(t, run.boot2)
	for table, rows := range run.crashed {
		if _, ok := reclaimedTables[table]; ok {
			continue
		}
		for key := range rows {
			if orphan[table][key] {
				first, second := left1[table][key], left2[table][key]
				if first || second {
					t.Errorf("unpublished %s row %s remains after boot (first: %t, second: %t)", table, key, first, second)
				}
				continue
			}
			if _, ok := run.boot1[table][key]; !ok {
				t.Errorf("acknowledged %s row %s is gone after boot", table, key)
			}
		}
	}
	// The outbox is checked for settlement only: every committed event is one
	// the drain publishes rather than discards, and none is left queued.
	// Delivery to subscribers, in order and across restarts, is
	// TestDrainPreservesOrderAcrossFailedPublishesAndRestart's to prove.
	for _, event := range rowsOf(t, run.crashed, "event_outbox") {
		if event["topic"] == "" || !json.Valid([]byte(event["data_json"].(string))) {
			t.Errorf("committed event %v would be discarded as malformed", event["event_id"])
		}
	}
	for _, dump := range []storeDump{run.boot1, run.boot2} {
		if queued := len(dump["event_outbox"]); queued != 0 {
			t.Errorf("%d committed events left unsettled after boot", queued)
		}
	}
	checkCallsHaveResults(t, run.boot1)
	checkCallsHaveResults(t, run.boot2)
	notes := crashNotes(t, run.crashed)
	for i, dump := range []storeDump{run.boot1, run.boot2} {
		persisted := crashNotes(t, dump)
		maps.DeleteFunc(persisted, func(id, note string) bool { return notes[id] == "" && note == rerunNote })
		if !maps.Equal(notes, persisted) {
			t.Errorf("boot %d changed acknowledged agent notes: before %v, after %v", i+1, notes, persisted)
		}
	}
	users := map[string]int{}
	results := map[string]int{}
	for _, msg := range rowsOf(t, run.boot2, "messages") {
		if msg["role"] == "user" && msg["authority"] == string(wire.ContentAuthorityUser) {
			users[msg["content"].(string)]++
		}
		if id, _ := msg["tool_result_call_id"].(string); id != "" {
			results[id]++
		}
	}
	for content, count := range users {
		if count > 1 {
			t.Errorf("user boundary %q stored %d times", content, count)
		}
	}
	for id, count := range results {
		if count > 1 {
			t.Errorf("tool call %s has %d results", id, count)
		}
	}
	for _, attempt := range rowsOf(t, run.boot2, "turn_attempts") {
		if attempt["status"] == "running" {
			t.Errorf("turn attempt %v still running after boot", attempt["id"])
		}
	}
	finalizing := map[any]bool{}
	for _, attempt := range rowsOf(t, run.crashed, "turn_attempts") {
		if attempt["status"] == "running" && attempt["phase"] == "finalizing" {
			finalizing[attempt["turn_id"]] = true
		}
	}
	for _, turn := range rowsOf(t, run.boot2, "turns") {
		switch {
		case turn["status"] == "running":
			t.Errorf("turn %v still running after boot", turn["id"])
		case finalizing[turn["id"]] && turn["status"] != "complete":
			t.Errorf("turn %v committed its finalizing checkpoint but is %v after boot", turn["id"], turn["status"])
		}
	}
	changed := diffDumps(withoutVolatile(run.boot1), withoutVolatile(run.boot2))
	if len(changed) > 0 {
		t.Errorf("second boot changed the store:\n%s", strings.Join(changed, "\n"))
	}
	minPrompt := minRecoveredPromptLines(t, run.crashed)
	settled, rerun := splitRerun(run.prompt)
	if !promptSettledPrefix(settled, reference.prompt, minPrompt, lostResults(t, run.crashed)) {
		t.Errorf("prompt after recovery (len=%d, min=%d) is not the uninterrupted prompt up to its settled point:\n got %+v\nwant prefix of %+v", len(settled), minPrompt, settled, reference.prompt)
	}
	if len(rerun) > 0 && !slices.ContainsFunc(rerun, func(line promptLine) bool { return line.Content == rerunAnswer }) {
		t.Errorf("the prompt ran again without an answer: %+v", rerun)
	}
	checkOneAnswer(t, run, len(rerun) > 0)
}

// checkOneAnswer holds a store to the rule that a stored answer ends its turn.
// From its commit on the next start keeps that answer, runs nothing again and
// closes the turn; before it the prompt runs again, unless the turn says why not.
func checkOneAnswer(t *testing.T, run crashRun, ranAgain bool) {
	t.Helper()
	answers := func(dump storeDump) map[string]int {
		found := map[string]int{}
		for _, msg := range rowsOf(t, dump, "messages") {
			content, _ := msg["content"].(string)
			// A reply the cut left unfinished on screen stays as a withdrawn draft.
			if msg["draft_status"] == string(wire.DraftStatusWithdrawn) {
				continue
			}
			if msg["role"] == string(wire.MessageRoleAssistant) && msg["visibility"] == string(wire.MessageVisibilityTranscript) &&
				(content == turnAnswer || content == rerunAnswer) {
				found[content]++
			}
		}
		return found
	}
	answered := answers(run.crashed)[turnAnswer] > 0
	for i, dump := range []storeDump{run.boot1, run.boot2} {
		got := answers(dump)
		want := map[string]int{}
		switch {
		case answered:
			want[turnAnswer] = 1
		case ranAgain:
			want[rerunAnswer] = 1
		}
		if !maps.Equal(got, want) {
			t.Errorf("boot %d shows the answers %v, want %v", i+1, got, want)
		}
	}
	if !answered {
		if ranAgain || len(run.crashed["prompt_submissions"]) == 0 {
			return
		}
		for _, turn := range rowsOf(t, run.boot2, "turns") {
			if turn["status"] == "interrupted" && turn["error"] != "" {
				return
			}
		}
		t.Error("the prompt has no answer, did not run again, and its turn does not say why")
		return
	}
	if ranAgain {
		t.Error("the prompt ran again although its answer was stored")
	}
	if got, want := len(run.boot2["invocation_receipts"]), len(run.crashed["invocation_receipts"]); got != want {
		t.Errorf("the turn has %d calls after its restart, want the %d before it", got, want)
	}
	for _, submission := range rowsOf(t, run.boot1, "prompt_submissions") {
		if submission["status"] != "complete" {
			t.Errorf("the answered prompt is %v after the start", submission["status"])
		}
	}
	for _, turn := range rowsOf(t, run.boot1, "turns") {
		if turn["status"] != "complete" {
			t.Errorf("the answered turn is %v after the start", turn["status"])
		}
	}
	for _, head := range rowsOf(t, run.boot1, "session_turn_heads") {
		if head["closeout_attempt_id"] == nil {
			t.Error("the answered turn has no closeout after the start")
		}
	}
}

// splitRerun parts what the killed turn left from what the prompt added when
// the host ran it again after the start.
func splitRerun(prompt []promptLine) (settled, rerun []promptLine) {
	for i, line := range prompt {
		if line.Content == rerunNote || slices.ContainsFunc(line.ToolCalls, func(call wire.ToolCall) bool { return call.ID == rerunCall }) {
			return prompt[:i], prompt[i:]
		}
	}
	return prompt, nil
}

// lostResults names the calls that had completed at the cut while their result
// was not stored. Recovery answers them with what it knows of the call.
func lostResults(t *testing.T, crashed storeDump) map[string]bool {
	t.Helper()
	lost := map[string]bool{}
	for _, receipt := range rowsOf(t, crashed, "invocation_receipts") {
		if receipt["status"] == string(wire.InvocationStatusCompleted) {
			lost[receipt["tool_call_id"].(string)] = true
		}
	}
	for _, msg := range rowsOf(t, crashed, "messages") {
		if id, _ := msg["tool_result_call_id"].(string); id != "" {
			delete(lost, id)
		}
	}
	return lost
}

// minRecoveredPromptLines counts provider-facing transcript messages already
// stored before the crash so recovery cannot satisfy the prefix check by
// dropping persisted history.
func minRecoveredPromptLines(t *testing.T, crashed storeDump) int {
	t.Helper()
	count := 0
	for _, msg := range rowsOf(t, crashed, "messages") {
		if msg["kind"] == string(wire.MessageKindAgentNote) {
			continue
		}
		if vis, _ := msg["visibility"].(string); vis != "" && vis != string(wire.MessageVisibilityTranscript) {
			continue
		}
		switch msg["role"] {
		case string(wire.MessageRoleUser), string(wire.MessageRoleAssistant), string(wire.MessageRoleTool):
			count++
		}
	}
	return count
}

func withoutVolatile(dump storeDump) storeDump {
	out := maps.Clone(dump)
	for table := range bootVolatile {
		delete(out, table)
	}
	return out
}

// promptSettledPrefix holds a recovered prompt to the uninterrupted one line
// by line, requiring at least minLines messages to come back. Two departures
// follow from an unsettled phase: a call no result answers yet is left out of
// its assistant line, and a call whose effect was in flight or whose result was
// lost is answered by the host.
func promptSettledPrefix(got, want []promptLine, minLines int, lost map[string]bool) bool {
	if len(got) < minLines || len(got) > len(want) {
		return false
	}
	answered := map[string]bool{}
	for _, line := range got {
		if line.ToolCallID != "" {
			answered[line.ToolCallID] = true
		}
	}
	for i, line := range got {
		expected := want[i]
		if line.Role == "assistant" {
			expected.ToolCalls = slices.DeleteFunc(slices.Clone(expected.ToolCalls), func(call wire.ToolCall) bool { return !answered[call.ID] })
			if len(line.ToolCalls) == 0 && len(expected.ToolCalls) == 0 {
				line.ToolCalls, expected.ToolCalls = nil, nil
			}
		}
		if line.Role == "tool" && line.ToolCallID == expected.ToolCallID &&
			(lost[line.ToolCallID] || slices.Contains(line.Codes, "TOOL_OWNER_INTERRUPTED")) {
			continue
		}
		a, _ := json.Marshal(line)
		b, _ := json.Marshal(expected)
		if string(a) != string(b) {
			return false
		}
	}
	return true
}

func TestPromptSettledPrefixRequiresStoredMinimum(t *testing.T) {
	want := []promptLine{
		{Role: "user", Content: "first prompt"},
		{Role: "assistant", Content: "first reply"},
	}
	if promptSettledPrefix(nil, want, 1, nil) {
		t.Fatal("empty recovered prompt accepted when 1 message was stored before crash")
	}
	if promptSettledPrefix(want[:1], want, 2, nil) {
		t.Fatal("truncated recovered prompt accepted when 2 messages were stored before crash")
	}
	if !promptSettledPrefix(want, want, 2, nil) {
		t.Fatal("complete recovered prompt rejected at stored minimum")
	}
}

// Killed at any commit of a turn and booted twice, the store keeps every
// acknowledged row, fences the turn, runs an unanswered prompt again to its
// answer and an answered one never, stays consistent, and the second boot changes nothing (invariant P1).
func TestTurnSurvivesKillAtEveryCommitPoint(t *testing.T) {
	switch os.Getenv(crashModeEnv) {
	case "turn":
		runTurnChild(t, os.Getenv(crashDirEnv), os.Getenv(crashAtEnv))
		return
	case "boot":
		runBootChild(t, os.Getenv(crashDirEnv))
		return
	}
	dir := t.TempDir()
	clean, err := runCrashChild("turn", dir, "")
	testutil.FailErr(t, "uninterrupted turn", err)
	if clean.code != finishedExit {
		t.Fatalf("uninterrupted turn exited %d\n%s", clean.code, clean.output)
	}
	// Every child uses the uninterrupted turn's ordered executable search list.
	commandPath, err := os.ReadFile(filepath.Join(dir, crashCommandPath))
	testutil.FailErr(t, "read reference command PATH", err)
	t.Setenv("LYCAON_COMMAND_PATH", string(commandPath))
	storeTemplate, err := os.ReadFile(filepath.Join(dir, crashStoreTemplate))
	testutil.FailErr(t, "read reference store template", err)
	points := readCommitPoints(t, dir)
	boot, err := runCrashChild("boot", dir, "")
	testutil.FailErr(t, "boot uninterrupted store", err)
	reference := readCrashRun(t, dir, boot)
	notes := crashNotes(t, reference.crashed)
	if len(notes) != 1 || !slices.Contains(slices.Collect(maps.Values(notes)), crashAssistantNote) {
		t.Fatalf("uninterrupted fixture must persist its authored note: %v", notes)
	}
	providerCopies := 0
	for _, line := range reference.prompt {
		if line.Role == string(wire.MessageRoleAssistant) && line.Content == crashAssistantNote {
			providerCopies++
		}
	}
	if providerCopies != 1 {
		t.Fatalf("uninterrupted provider history has %d copies of the authored note, want one", providerCopies)
	}
	checkCrashRun(t, reference, reference)
	slices.Sort(reference.recovered)
	t.Logf("%d commit points:\n%s", len(points), strings.Join(points, "\n"))
	t.Logf("%d recovery entries settled over two boots:\n%s", len(reference.recovered), strings.Join(slices.Compact(reference.recovered), "\n"))
	requirePinnedCommitPoints(t, points)

	runs := killAndBoot(t, points, storeTemplate)
	for i, point := range points {
		t.Run(point, func(t *testing.T) {
			run := runs[i]
			testutil.FailErr(t, "run children", run.err)
			if run.kill.code != crashExit {
				t.Fatalf("turn child exited %d, not at the commit point\n%s", run.kill.code, run.kill.output)
			}
			recovered := readCrashRun(t, run.dir, run.boot)
			checkCrashRun(t, recovered, reference)
			checkInterruptedReceipts(t, recovered)
			switch point {
			case "turn_attempts:update turns:update #2":
				checkProviderCompletionCut(t, recovered, 0, false)
			case "content_blob_objects:insert model_outputs:insert #1":
				checkProviderCompletionCut(t, recovered, 0, true)
			case "turn_attempts:update turns:update #4":
				checkProviderCompletionCut(t, recovered, 1, false)
			case "content_blob_objects:insert model_outputs:insert #2":
				checkProviderCompletionCut(t, recovered, 1, true)
			}
		})
	}
}

// checkInterruptedReceipts holds each call that the kill cut off to what its
// rows prove: it did not run while it was not handed to its tool or nothing in
// its program had started, it ran once its program finished, and otherwise
// nobody knows.
func checkInterruptedReceipts(t *testing.T, run crashRun) {
	t.Helper()
	parents, states := map[any]any{}, map[any]any{}
	for _, program := range rowsOf(t, run.crashed, "invocation_programs") {
		parents[program["id"]] = program["parent_receipt_id"]
		states[program["parent_receipt_id"]] = program["state"]
	}
	began := map[any]bool{}
	for _, execution := range rowsOf(t, run.crashed, "invocation_program_executions") {
		if execution["owner_started"] == float64(1) {
			began[parents[execution["program_id"]]] = true
		}
	}
	for _, progress := range rowsOf(t, run.crashed, "invocation_program_progress") {
		began[parents[progress["program_id"]]] = true
	}
	for _, cut := range rowsOf(t, run.crashed, "invocation_receipts") {
		if cut["status"] != "running" {
			continue
		}
		var want any = float64(0)
		switch state, hasProgram := states[cut["id"]]; {
		case cut["invoked"] != nil:
		case state == "completed" || state == "failed":
			want = float64(1)
		case !hasProgram || began[cut["id"]]:
			want = nil
		}
		for _, dump := range []storeDump{run.boot1, run.boot2} {
			for _, row := range rowsOf(t, dump, "invocation_receipts") {
				if row["id"] != cut["id"] {
					continue
				}
				if row["status"] != "interrupted" || row["invoked"] != want || (row["failure_retryable"] == float64(1)) != (want == float64(0)) {
					t.Errorf("receipt %v cut with invoked %v recovered as status %v, invoked %v, retryable %v; want invoked %v",
						row["id"], cut["invoked"], row["status"], row["invoked"], row["failure_retryable"], want)
				}
			}
		}
	}
}

// The commit observer fires before durability. The marker and subsequent
// output commits bracket the state where the provider finished without a body.
func checkProviderCompletionCut(t *testing.T, run crashRun, priorOutputs int, markerDurable bool) {
	t.Helper()
	if got := len(run.crashed["model_outputs"]); got != priorOutputs {
		t.Fatalf("model outputs at the cut = %d, want %d", got, priorOutputs)
	}
	for _, dump := range []storeDump{run.boot1, run.boot2} {
		for key, output := range run.crashed["model_outputs"] {
			if dump["model_outputs"][key] != output {
				t.Error("recovery changed model outputs")
			}
		}
		for _, message := range rowsOf(t, dump, "messages") {
			if message["role"] != "assistant" || message["content"] == rerunNote || message["content"] == rerunAnswer {
				continue
			}
			id, err := json.Marshal([]any{message["id"]})
			testutil.FailErr(t, "encode assistant message identity", err)
			if _, exists := run.crashed["messages"][string(id)]; !exists {
				t.Error("recovery published an assistant message that was absent at the cut")
			}
		}
	}
	attempts := rowsOf(t, run.crashed, "turn_attempts")
	if len(attempts) != 1 {
		t.Fatalf("attempts at the cut = %d, want one", len(attempts))
	}
	var marker struct {
		AttemptID string `json:"provider_completed_attempt_id"`
		OutputID  string `json:"provider_completed_output_id"`
	}
	testutil.FailErr(t, "decode provider completion checkpoint", json.Unmarshal([]byte(attempts[0]["checkpoint_json"].(string)), &marker))
	outputExists := slices.ContainsFunc(rowsOf(t, run.crashed, "model_outputs"), func(output map[string]any) bool {
		return output["id"] == marker.OutputID
	})
	if !markerDurable {
		if marker.OutputID != "" && !outputExists {
			t.Fatal("the next provider completion marker survived a cut before its commit")
		}
		return
	}
	if marker.AttemptID != attempts[0]["id"] || marker.OutputID == "" {
		t.Fatal("provider completion marker is missing at the output cut")
	}
	if outputExists {
		t.Fatal("provider output already exists at the output cut")
	}
	// TestOutputCrashBoundary covers recovery of a persisted prompt submission.
	const reason = "The provider completed, but its output was not durably published."
	for _, dump := range []storeDump{run.boot1, run.boot2} {
		for _, table := range []string{"turns", "turn_attempts"} {
			rows := slices.DeleteFunc(rowsOf(t, dump, table), func(row map[string]any) bool {
				id, err := json.Marshal([]any{row["id"]})
				testutil.FailErr(t, "encode row identity", err)
				_, atCut := run.crashed[table][string(id)]
				return !atCut
			})
			if len(rows) != 1 || rows[0]["status"] != "interrupted" || rows[0]["error"] != reason {
				t.Errorf("%s did not record the provider-completed unpublished interruption", table)
			}
		}
	}
}

// requirePinnedCommitPoints fails when the turn gains, loses or reshapes a
// commit, so each new commit point joins the sweep deliberately.
func requirePinnedCommitPoints(t *testing.T, points []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "turn-commit-points.txt"))
	testutil.FailErr(t, "read pinned commit points", err)
	pinned := strings.Split(strings.TrimSpace(string(raw)), "\n")
	got := slices.Sorted(slices.Values(points))
	slices.Sort(pinned)
	if !slices.Equal(got, pinned) {
		t.Fatalf("turn commit points changed; review each and update testdata/turn-commit-points.txt to:\n%s", strings.Join(got, "\n"))
	}
}

// The sweep re-executes this test binary as a child in one of two modes.
const (
	crashModeEnv = "PW_TURN_CRASH_MODE"
	crashDirEnv  = "PW_TURN_CRASH_DIR"
	crashAtEnv   = "PW_TURN_CRASH_AT"
	crashExit    = 75
	finishedExit = 76
	crashStore   = "wiring-test.db"
	crashLog     = "commits.log"
	crashSession = "session-id"
	crashKilled  = "killed.json"
	crashBoot1   = "boot1.json"
	crashBoot2   = "boot2.json"
	crashPrompt  = "prompt.json"
)

const (
	crashCommandPath   = "command-path"
	crashStoreTemplate = "empty-store-template.db"
)

// commitTracer names each commit on the host's store by the table operations
// it carried and that label's occurrence since arming, and can exit the
// process as the commit happens, before it is durable.
type commitTracer struct {
	killAt string
	armed  atomic.Bool
	mu     sync.Mutex
	seen   map[string]int
	log    *os.File
}

// Full-text shadow tables change with segment merges, not with the write.
var ftsShadow = regexp.MustCompile(`_fts_(data|idx|docsize|config|content)$`)

func newCommitTracer(t *testing.T, killAt, logPath string) *commitTracer {
	t.Helper()
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	testutil.FailErr(t, "open commit log", err)
	return &commitTracer{killAt: killAt, seen: map[string]int{}, log: log}
}

// observe is the store's commit observer.
func (c *commitTracer) observe(writes []db.TableWrite) {
	if !c.armed.Load() {
		return
	}
	ops := map[string]bool{}
	for _, write := range writes {
		if !ftsShadow.MatchString(write.Table) {
			ops[write.Table+":"+write.Op] = true
		}
	}
	if len(ops) > 0 {
		c.commit(strings.Join(slices.Sorted(maps.Keys(ops)), " "))
	}
}

func (c *commitTracer) commit(label string) {
	c.mu.Lock()
	c.seen[label]++
	point := label + " #" + strconv.Itoa(c.seen[label])
	if point == c.killAt {
		os.Exit(crashExit)
	}
	_, _ = fmt.Fprintln(c.log, point)
	c.mu.Unlock()
}

const (
	crashAssistantNote = "Reading the notes."
	turnAnswer         = "Finished."
	rerunNote          = "Reading the notes again."
	rerunAnswer        = "Finished again."
	rerunCall          = "call-again"
)

// crashTurnModel answers a turn with one tool call, then the closing answer.
// Its words after a restart are its own, so a check can tell them apart.
type crashTurnModel struct {
	calls     atomic.Int32
	restarted bool
}

func (m *crashTurnModel) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if len(req.Tools) == 0 {
		return &modelcall.Completion{Content: "Chat."}, nil
	}
	id, note, answer := "call-1", crashAssistantNote, turnAnswer
	if m.restarted {
		id, note, answer = rerunCall, rerunNote, rerunAnswer
	}
	if m.calls.Add(1) > 1 {
		return &modelcall.Completion{Content: answer}, nil
	}
	out := toolCall(id, "command", map[string]any{"command": "cat notes.txt"})
	out.Content = note
	return out, nil
}

func (m *crashTurnModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return streamed(m.Complete(ctx, req))
}

// runTurnChild drives one turn on dir and exits: at the named commit point, or
// with finishedExit once the turn and its event delivery have settled.
func runTurnChild(t *testing.T, dir, killAt string) {
	tracer := newCommitTracer(t, killAt, filepath.Join(dir, crashLog))
	disableScanCadence(t, dir)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	h := wiring.BuildForTestAt(t, dir, wiring.WithLLMClient(&crashTurnModel{}), wiring.WithStoreCommitObserver(tracer.observe))
	if killAt == "" {
		commandPath := []byte(hostexec.ResolvedPathValue())
		testutil.FailErr(t, "record reference command PATH", os.WriteFile(filepath.Join(dir, crashCommandPath), commandPath, 0o600))
		wiring.CloneDatabaseBaseline(t, filepath.Join(dir, crashStoreTemplate))
	}
	project := h.ProjectDir(t, "project")
	// The project's settle capability is the fixture's, not the host's: a
	// controlled stream proves order on every platform.
	repochangetest.ControlStream(t, project, repochange.SettleQuiet)
	testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(project, "notes.txt"), []byte("first note\nsecond note\n"), 0o644))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, project)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	testutil.FailErr(t, "record session", os.WriteFile(filepath.Join(dir, crashSession), []byte(sess.ID), 0o600))
	settleProjectWatch(t, project, func() {
		credentials := h.Sessions.Manager.ToolContext.CredentialFiles
		credentials.Start(sess.ProjectID)
		testutil.FailErr(t, "index project roots before arming", credentials.Await(t.Context(), tools.CredentialWait{ProjectID: sess.ProjectID}))
	})
	tracer.armed.Store(true)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Read the notes.")
	testutil.FailErr(t, "prompt", err)
	// The turn ends with the session's idle commit, after Prompt returns.
	wiring.WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	waitForOutboxDrained(t, h)
	tracer.armed.Store(false)
	os.Exit(finishedExit)
}

// disableScanCadence turns security scanners off in the device configuration
// both children boot from. The turn writes no scan state, but the cadence
// schedules a scan for each watched write, and the time that scan comes due
// would decide which of the two boots re-arms it.
func disableScanCadence(t *testing.T, dir string) {
	t.Helper()
	configDir := filepath.Join(dir, "config")
	testutil.FailErr(t, "create device configuration", os.MkdirAll(configDir, 0o700))
	testutil.FailErr(t, "turn security scanners off", os.WriteFile(filepath.Join(configDir, "security-scanners.yaml"), []byte("enabled: false\n"), 0o600))
}

// settleProjectWatch starts the project's watch with ensureWatch and returns
// once every delivery for it has run its observers, so none of them commits
// after the tracer is armed.
func settleProjectWatch(t *testing.T, project string, ensureWatch func()) {
	t.Helper()
	ensureWatch()
	if status := repochange.SettleRootStatus(t.Context(), project, time.Hour); status != repochange.SettleQuiet {
		t.Fatalf("the project watch settled with status %d, want quiet", status)
	}
}

// runBootChild boots the host left on dir twice, as the engine's next two
// starts would, and writes the store after each and the prompt after the second.
func runBootChild(t *testing.T, dir string) {
	crashed := dumpStore(t, filepath.Join(dir, crashStore))
	writeCrashJSON(t, filepath.Join(dir, crashKilled), crashed)
	staging := crashed["source_manifest_staging"]
	// Settled recovery entries are logged at debug.
	t.Setenv("LYCAON_LOG_LEVEL", "debug")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	// Background retention can stamp FTS maintenance rows after either boot.
	t.Setenv("LYCAON_STORE_RETENTION", "0")
	boot := func(name, dump string) {
		t.Run(name, func(t *testing.T) {
			opts := []wiring.Option{wiring.WithLLMClient(&crashTurnModel{restarted: true})}
			var stagingDeletes chan struct{}
			if dump == crashBoot1 && len(staging) > 0 {
				// The crashed turn's staging belongs to the background snapshot sweep.
				stagingDeletes = make(chan struct{}, 1)
				opts = append(opts, observeCrashStagingDeletes(stagingDeletes))
			}
			h := wiring.BuildForTestAt(t, dir, opts...)
			h.Start(t)
			// At rest, recovery has ended and an unanswered prompt has run again.
			testutil.FailErr(t, "let the host come to rest", h.Server.WaitForBackground(t.Context()))
			if stagingDeletes != nil {
				waitForCrashStaging(t, h, staging, stagingDeletes)
			}
			if dump == crashBoot2 {
				writeCrashJSON(t, filepath.Join(dir, crashPrompt), assembledPrompt(t, h, dir))
			}
		})
		writeCrashJSON(t, filepath.Join(dir, dump), dumpStore(t, filepath.Join(dir, crashStore)))
	}
	boot("first", crashBoot1)
	boot("second", crashBoot2)
}

// Generated identifiers differ between the reference run and a crashed one.
var runIdentity = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// promptLine is the model-facing part of one assembled history message.
type promptLine struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	ToolCalls  []wire.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Codes      []string        `json:"codes,omitempty"`
}

func assembledPrompt(t *testing.T, h *wiring.Harness, dir string) []promptLine {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, crashSession))
	testutil.FailErr(t, "read session id", err)
	sess, err := h.Store.Sessions.Get(t.Context(), string(raw))
	testutil.FailErr(t, "read session", err)
	history, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read history", err)
	assembled, _ := promptassembly.Assemble(sess, history, promptassembly.Config{})
	// Apply the provider's history projection. Loop history keeps durable agent notes
	// for guard decisions, and provider assembly removes notes still carried there.
	messages := wire.FilterProviderPromptHistory(assembled)
	lines := make([]promptLine, len(messages))
	for i, msg := range messages {
		content := runIdentity.ReplaceAllString(strings.ReplaceAll(msg.Content, dir, "<dir>"), "<id>")
		lines[i] = promptLine{Role: string(msg.Role), Content: content, ToolCalls: msg.ToolCalls}
		if msg.ToolResult != nil {
			lines[i].ToolCallID = msg.ToolResult.ToolCallID
			lines[i].Codes = msg.ToolResult.Codes
		}
	}
	return lines
}

func writeCrashJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	testutil.FailErr(t, "encode "+filepath.Base(path), err)
	testutil.FailErr(t, "write "+filepath.Base(path), os.WriteFile(path, raw, 0o600))
}

func readCrashJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+filepath.Base(path), err)
	testutil.FailErr(t, "decode "+filepath.Base(path), json.Unmarshal(raw, value))
}

// crashChild is one finished child process.
type crashChild struct {
	code   int
	output string
}

// runCrashChild runs this binary in mode on dir; it is safe to call from any
// goroutine.
func runCrashChild(mode, dir, killAt string) (crashChild, error) {
	return runChildTest("TestTurnSurvivesKillAtEveryCommitPoint", mode+" at "+killAt,
		crashModeEnv+"="+mode, crashDirEnv+"="+dir, crashAtEnv+"="+killAt)
}

// runChildTest runs one test of this binary in a process of its own.
func runChildTest(test, step string, env ...string) (crashChild, error) {
	child := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v")
	child.Env = append(os.Environ(), env...)
	output, err := child.CombinedOutput()
	var exited *exec.ExitError
	switch {
	case err == nil:
		return crashChild{output: string(output)}, nil
	case errors.As(err, &exited):
		return crashChild{code: exited.ExitCode(), output: string(output)}, nil
	}
	return crashChild{}, fmt.Errorf("child %s: %w\n%s", step, err, output)
}

func readCommitPoints(t *testing.T, dir string) []string {
	t.Helper()
	file, err := os.Open(filepath.Join(dir, crashLog))
	testutil.FailErr(t, "open commit log", err)
	defer func() { _ = file.Close() }()
	var points []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		points = append(points, scanner.Text())
	}
	testutil.FailErr(t, "read commit log", scanner.Err())
	return points
}

// waitForOutboxDrained returns once delivery has emptied the outbox; the test
// deadline bounds it.
func waitForOutboxDrained(t *testing.T, h *wiring.Harness) {
	t.Helper()
	for {
		var queued int
		testutil.FailErr(t, "count queued events", h.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM event_outbox`).Scan(&queued))
		if queued == 0 {
			return
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("outbox still holds %d events", queued)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
