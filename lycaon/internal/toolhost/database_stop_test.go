package toolhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDatabaseStopRecordsNotAvailable(t *testing.T) {
	err := &shell.StatementError{
		Index: 2,
		Err: &recordrelations.NotAvailableError{
			Relation: recordrelations.Observations,
			Kind:     recordrelations.SessionKind,
			Scope:    "project",
			Reader:   "coordinator",
			Reason:   "scope_widening",
		},
	}
	stop := projectpaths.DatabaseStop(shell.RecordsNotAvailable, err, shell.Result{})
	if stop.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_NOT_AVAILABLE", stop.Code)
	}
	if stop.Data["database_relation"] != "observations" ||
		stop.Data["records_kind"] != "session" ||
		stop.Data["records_reader"] != "coordinator" ||
		stop.Data["records_scope"] != "project" {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
	}
	if code, text := databaseGuestRefusal(err); code != "COMMAND_RECORDS_NOT_AVAILABLE" || text != code {
		t.Fatalf("databaseGuestRefusal = %q %q, want COMMAND_RECORDS_NOT_AVAILABLE", code, text)
	}
}

func TestDatabaseStopRecordsCopyRefused(t *testing.T) {
	cause := &shell.StatementError{
		Index: 2,
		Err: &shell.CopyRefusedError{
			Relations: []string{"messages", "observations"},
			Target:    "notes",
		},
	}
	stop := projectpaths.DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
	if stop.Code != policycode.CommandRecordsCopyRefused {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_COPY_REFUSED", stop.Code)
	}
	gotRels, _ := stop.Data["records_read"].([]string)
	if !slices.Equal(gotRels, []string{"messages", "observations"}) {
		t.Fatalf("records_read = %v, want [messages observations]", stop.Data["records_read"])
	}
	if stop.Data["records_save_target"] != "notes" {
		t.Fatalf("records_save_target = %v, want notes", stop.Data["records_save_target"])
	}
	if code, text := databaseGuestRefusal(cause); code != "COMMAND_RECORDS_COPY_REFUSED" || text != code {
		t.Fatalf("databaseGuestRefusal = %q %q, want COMMAND_RECORDS_COPY_REFUSED", code, text)
	}
}

// scriptStep is one statement or dot command. carries names the connection
// state it sets, if any, by the fact that reports the state as lost.
type scriptStep struct {
	text, carries string
	// noRow marks an insert that sets changes() to 0 and leaves
	// last_insert_rowid() alone.
	noRow bool
}

// missing is the statement that stops each script. Its backquotes need a
// longer fence when the stop quotes it.
const missing = "INSERT INTO missing VALUES('``')"

// continueScript does what a stop tells the author: rebuild the connection
// state it names, then run the script from the statement it quotes. Without a
// place to continue from, nothing was saved and the script runs again.
//
// Temporary rows that cannot be made again leave no place either. Then it
// returns how many statements the stop says are saved.
func continueScript(t *testing.T, steps []scriptStep, lines []int, facts map[string]any) (rest []scriptStep, kept int) {
	t.Helper()
	line, _ := facts["database_resume_line"].(float64)
	if line == 0 || facts["database_lost_rows"] == true && facts["database_commits"] == float64(0) {
		return steps, len(steps)
	}
	text := quoted(t, facts["database_resume_text"])
	skip, _ := facts["database_resume_repeat"].(float64)
	for i, step := range steps {
		if lines[i] != int(line) || step.text != text {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		if facts["database_resume_saved"] == true {
			i++
		}
		if facts["database_lost_rows"] == true {
			return nil, i
		}
		var out []scriptStep
		for _, earlier := range steps[:i] {
			if earlier.carries != "" && facts[earlier.carries] == true {
				out = append(out, earlier)
			}
		}
		corrected := slices.DeleteFunc(slices.Clone(steps[i:]), func(s scriptStep) bool { return s.text == missing })
		return append(out, writeLostResults(t, corrected, facts)...), len(steps)
	}
	t.Fatalf("the stop quotes %q at line %v, which the script does not hold", text, line)
	return nil, 0
}

// quoted reads the text of a code span as Markdown does.
func quoted(t *testing.T, fact any) string {
	t.Helper()
	span, _ := fact.(string)
	text := strings.TrimLeft(span, "`")
	fence := span[:len(span)-len(text)]
	text, closed := strings.CutSuffix(text, fence)
	if fence == "" || !closed || strings.Contains(text, fence) {
		t.Fatalf("the stop does not quote its statement: %q", span)
	}
	if inner, ok := strings.CutPrefix(text, " "); ok && strings.HasSuffix(inner, " ") {
		return inner[:len(inner)-1]
	}
	return text
}

// writeLostResults writes the reported results instead of the calls, until a
// statement gives each function a new result.
func writeLostResults(t *testing.T, steps []scriptStep, facts map[string]any) []scriptStep {
	t.Helper()
	var lost []string
	if fact, ok := facts["database_lost_functions"]; ok {
		encoded, err := json.Marshal(fact)
		testutil.FailErr(t, "encode the lost results", err)
		testutil.FailErr(t, "read the lost results", json.Unmarshal(encoded, &lost))
	}
	for _, result := range lost {
		call, value, ok := strings.Cut(result, " = ")
		if !ok {
			t.Fatalf("unreadable result %q", result)
		}
		for i, step := range steps {
			steps[i].text = strings.ReplaceAll(step.text, call, value)
			if strings.HasPrefix(step.text, "INSERT") && (call != "last_insert_rowid()" || !step.noRow) {
				break
			}
		}
	}
	return steps
}

// Following a stop saves exactly what the uninterrupted script would have:
// no write is skipped and none is repeated, wherever the script failed. Every
// run has a table of its own, and one database holds at most 256 objects.
func TestDatabaseStopContinuesWithoutSkippingOrRepeatingAWrite(t *testing.T) {
	const attached, temporary, parameter = "database_lost_attachments", "database_lost_temporary", "database_lost_parameters"
	insert := func(v int) scriptStep { return scriptStep{text: fmt.Sprintf("INSERT INTO kept VALUES(%d)", v)} }
	begin, commit := scriptStep{text: "BEGIN"}, scriptStep{text: "COMMIT"}
	scripts := map[string][]scriptStep{
		"implicit":     {insert(1), insert(1), insert(2), {text: "SELECT count(*) FROM kept"}, insert(1)},
		"explicit":     {insert(1), begin, insert(2), insert(1), commit, insert(1), begin, insert(3), commit},
		"rolled back":  {insert(1), begin, insert(2), {text: "ROLLBACK"}, insert(3)},
		"savepoint":    {insert(1), {text: "SAVEPOINT s"}, insert(2), {text: "RELEASE s"}, insert(3)},
		"dot commands": {{text: ".headers off"}, {text: ".parameter set :v 7", carries: parameter}, {text: "INSERT INTO kept VALUES(:v)"}, {text: ".parameter set :v 8", carries: parameter}, begin, {text: "INSERT INTO kept VALUES(:v)"}, commit, insert(9)},
		"temporary":    {{text: "CREATE TEMP TABLE held(i)", carries: temporary}, {text: "INSERT INTO held VALUES(5)", carries: temporary}, {text: "INSERT INTO kept SELECT i FROM held"}, begin, {text: "INSERT INTO held VALUES(6)", carries: temporary}, {text: "INSERT INTO kept SELECT i FROM held"}, commit, insert(1)},
		"attached":     {insert(1), {text: "ATTACH '@db/peer.db' AS peer", carries: attached}, {text: "INSERT INTO kept SELECT i FROM peer.facts"}, begin, {text: "INSERT INTO kept SELECT i FROM peer.facts"}, commit, {text: "DETACH peer", carries: attached}, insert(2)},
	}
	for _, function := range []string{"changes", "last_insert_rowid"} {
		use := scriptStep{text: "INSERT INTO kept SELECT 50+" + function + "()"}
		change := scriptStep{text: "INSERT INTO kept SELECT i+100 FROM kept WHERE i<3"}
		idle := scriptStep{text: "INSERT INTO kept SELECT 0 WHERE 0", noRow: true}
		scripts[function] = []scriptStep{insert(1), insert(2), use, change, use, begin, change, insert(1), use, commit, idle, use, insert(4)}
		scripts[function+" in a temporary table"] = []scriptStep{insert(1), insert(2), {text: "CREATE TEMP TABLE held AS SELECT " + function + "() AS i", carries: temporary}, {text: "INSERT INTO kept SELECT i FROM held"}, insert(3)}
		scripts[function+" beside a temporary table"] = []scriptStep{{text: "CREATE TEMP TABLE held(i)", carries: temporary}, {text: "INSERT INTO held VALUES(5),(6)", carries: temporary}, insert(1), idle, use, change, use}
	}
	scripts["temporary from saved"] = []scriptStep{insert(1), insert(2), {text: "CREATE TEMP TABLE held AS SELECT i FROM kept", carries: temporary}, insert(7), {text: "INSERT INTO kept SELECT i+10 FROM held"}, begin, {text: "INSERT INTO held SELECT i FROM kept", carries: temporary}, {text: "INSERT INTO kept SELECT i+20 FROM held"}, commit, insert(3)}
	scripts["temporary first"] = []scriptStep{{text: "CREATE TEMP TABLE held(i)", carries: temporary}, {text: "INSERT INTO held SELECT i FROM seeds", carries: temporary}, {text: "INSERT INTO kept SELECT i FROM held"}, {text: "DROP TABLE held", carries: temporary}, insert(1), insert(2)}
	for name, steps := range scripts {
		t.Run(name, func(t *testing.T) {
			n := newNamespaceFixture(t)
			n.setMode(t, api.SessionModeAgent)
			call := func(steps []scriptStep, inline bool, table string) command.ProgramOutcome {
				t.Helper()
				end := ";\n"
				if inline {
					end = "; "
				}
				var script strings.Builder
				for _, step := range steps {
					script.WriteString(strings.ReplaceAll(step.text, "kept", table))
					if strings.HasPrefix(step.text, ".") {
						script.WriteString("\n")
						continue
					}
					script.WriteString(end)
				}
				raw, err := n.f.Call(t, n.ctx, "sqlite3 \"$db/django.db\" <<'SQL'\n"+script.String()+"\nSQL")
				testutil.FailErr(t, "call", err)
				var out command.ProgramOutcome
				testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
				return out
			}
			saved := func(table string) string {
				t.Helper()
				out := call([]scriptStep{{text: "SELECT group_concat(i) FROM (SELECT i FROM kept ORDER BY rowid)"}}, false, table)
				if out.Status != 0 {
					t.Fatalf("read %s: %+v", table, out)
				}
				return strings.TrimSpace(out.Stdout)
			}
			if out := call([]scriptStep{{text: "CREATE TABLE seeds(i)"}, {text: "INSERT INTO seeds VALUES(31)"}}, false, "kept"); out.Status != 0 {
				t.Fatalf("seed %+v", out)
			}
			if raw, err := n.f.Call(t, n.ctx, `sqlite3 "$db/peer.db" "CREATE TABLE facts(i); INSERT INTO facts VALUES(41)"`); err != nil || strings.Contains(raw, "COMMAND_DATABASE") {
				t.Fatalf("seed peer %s %v", raw, err)
			}
			table := 0
			prepare := func() string {
				t.Helper()
				table++
				name := fmt.Sprintf("kept%d", table)
				if out := call([]scriptStep{{text: "CREATE TABLE kept(i)"}}, false, name); out.Status != 0 {
					t.Fatalf("prepare %s: %+v %+v", name, out, out.Refusal)
				}
				return name
			}
			for _, inline := range []bool{false, true} {
				if inline && name == "dot commands" {
					continue
				}
				whole := prepare()
				if out := call(steps, inline, whole); out.Status != 0 {
					t.Fatalf("%s: uninterrupted %+v", name, out)
				}
				want := saved(whole)
				for at := range len(steps) + 1 {
					broken := slices.Insert(slices.Clone(steps), at, scriptStep{text: missing})
					lines, line := make([]int, len(broken)), 1
					for i := range broken {
						lines[i] = line
						if !inline {
							line++
						}
					}
					target := prepare()
					out := call(broken, inline, target)
					if out.Refusal == nil {
						t.Fatalf("%s inline=%t at %d: %+v", name, inline, at, out)
					}
					for i := range broken {
						broken[i].text = strings.ReplaceAll(broken[i].text, "kept", target)
					}
					rest, kept := continueScript(t, broken, lines, out.Refusal.Details)
					rest = slices.DeleteFunc(rest, func(s scriptStep) bool { return s.text == missing })
					if len(rest) > 0 {
						if again := call(rest, inline, "kept"); again.Status != 0 {
							t.Errorf("%s inline=%t at %d: continuation %+v %+v", name, inline, at, again, again.Refusal)
						}
					}
					want := want
					if kept < len(broken) {
						if kept > at {
							kept--
						}
						partial := prepare()
						if out := call(steps[:kept], inline, partial); out.Status != 0 {
							t.Fatalf("%s: first %d statements %+v", name, kept, out)
						}
						want = saved(partial)
					}
					if got := saved(target); got != want {
						t.Errorf("%s inline=%t at %d: saved %q, want %q; facts %v", name, inline, at, got, want, out.Refusal.Details)
					}
				}
			}
		})
	}
}

// Databases that kept what they had are answered with the reason, and with
// nothing of the program saved.
func TestRefusedPythonDatabasesNameTheirReason(t *testing.T) {
	t.Parallel()
	refused := func(reason string, pending bool) *portablepython.DatabaseSettlement {
		root := portablepython.DatabaseRootOutcome{Root: "root.db", Outcome: portablepython.DatabaseRefused, Reason: reason, Objects: []string{"notes"}, ReviewPending: pending}
		return &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, RootOutcomes: []portablepython.DatabaseRootOutcome{root}}
	}
	shape := refused(string(shell.ShapeNullableKey), false)
	shape.RootOutcomes[0].Code = policycode.CommandDatabaseShapeUnsupported
	for name, tc := range map[string]struct {
		in     *portablepython.DatabaseSettlement
		code   policycode.Code
		reason string
		flags  []string
	}{
		"changed by another": {refused("stale_generation", false), policycode.CommandDatabaseStopped, string(shell.Execution), []string{"database_conflict"}},
		"review open":        {refused(string(shell.ReviewDenied), true), policycode.CommandDatabaseStopped, string(shell.ReviewRequired), nil},
		"review denied":      {refused(string(shell.ReviewDenied), false), policycode.CommandDatabaseStopped, string(shell.ReviewDenied), nil},
		"unsupported shape":  {shape, policycode.CommandDatabaseShapeUnsupported, "", []string{"database_shape_nullable_key"}},
		"limit":              {refused(string(shell.BudgetExceeded), false), policycode.CommandDatabaseStopped, string(shell.BudgetExceeded), nil},
		"recovery":           {refused(string(shell.Recovery), false), policycode.CommandDatabaseStateUnverified, string(shell.Recovery), nil},
		"unfinished program": {&portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3}, policycode.CommandDatabaseStopped, string(shell.Execution), []string{"database_discarded"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := PythonChangesStop(tc.in, nil)
			if got == nil || got.Code != tc.code || !got.NoFallback || got.Data["program_completed_effects"] != int64(0) || got.Data["program_effects_final"] != true {
				t.Fatalf("stop %+v, want %s", got, tc.code)
			}
			gotReason, _ := got.Data["database_reason"].(string)
			if gotReason != tc.reason {
				t.Errorf("database_reason = %q, want %q", gotReason, tc.reason)
			}
			var flags []string
			for key, value := range got.Data {
				if value == true && key != "program_effects_final" {
					flags = append(flags, key)
				}
			}
			if slices.Sort(flags); !slices.Equal(flags, tc.flags) {
				t.Errorf("flags %v, want %v", flags, tc.flags)
			}
			if objects, _ := got.Data["database_objects"].([]string); len(tc.in.RootOutcomes) > 0 && !slices.Equal(objects, []string{"notes"}) {
				t.Errorf("objects %v", objects)
			}
		})
	}
}

// Every change of a program is either counted as saved or named as missing, for
// every mixture of what can become of a database and of a file.
func TestEveryPythonChangeIsSavedOrNamed(t *testing.T) {
	t.Parallel()
	type part struct {
		fact string // empty when the change is saved
		add  func(*portablepython.DatabaseSettlement, *pythonruntime.SettlementReport, string)
	}
	root := func(outcome portablepython.DatabaseOutcome) func(*portablepython.DatabaseSettlement, *pythonruntime.SettlementReport, string) {
		return func(ds *portablepython.DatabaseSettlement, _ *pythonruntime.SettlementReport, name string) {
			ds.RootOutcomes = append(ds.RootOutcomes, portablepython.DatabaseRootOutcome{Root: name, Outcome: outcome})
		}
	}
	failed := func(reason pythonruntime.FileChangeFailure) func(*portablepython.DatabaseSettlement, *pythonruntime.SettlementReport, string) {
		return func(_ *portablepython.DatabaseSettlement, files *pythonruntime.SettlementReport, name string) {
			files.Failed = append(files.Failed, pythonruntime.FailedChange{Target: pythonruntime.CanonicalTarget{RelPath: name}, Reason: reason})
		}
	}
	parts := map[string]part{
		"saved.db":    {"", root(portablepython.DatabasePublished)},
		"waiting.db":  {"changes_waiting", root(portablepython.DatabaseDecided)},
		"replaced.db": {"changes_replaced", root(portablepython.DatabaseIncomplete)},
		"saved": {"", func(_ *portablepython.DatabaseSettlement, files *pythonruntime.SettlementReport, name string) {
			files.Published = append(files.Published, pythonruntime.PublishedChange{Target: pythonruntime.CanonicalTarget{RelPath: name}})
		}},
		"waiting": {"changes_waiting", func(_ *portablepython.DatabaseSettlement, files *pythonruntime.SettlementReport, name string) {
			files.Waiting = append(files.Waiting, pythonruntime.CanonicalTarget{RelPath: name})
		}},
		"conflict":   {"changes_conflicted", failed(pythonruntime.FileChangeConflict)},
		"refused":    {"changes_failed", failed(pythonruntime.FileChangeRefused)},
		"unresolved": {"changes_unresolved", failed(pythonruntime.FileChangeUnresolved)},
		"unmerged":   {"changes_unmerged", failed(pythonruntime.FileChangeUnmerged)},
		"unsaved":    {"changes_unsaved", failed(pythonruntime.FileChangeUnsaved)},
		"dependent":  {"changes_failed", failed(pythonruntime.FileChangeDependent)},
		"stopped":    {"changes_failed", failed(pythonruntime.FileChangeStopped)},
		"failed":     {"changes_failed", failed(pythonruntime.FileChangeFailed)},
	}
	names := slices.Sorted(maps.Keys(parts))
	for chosen := range 1 << len(names) {
		ds, files := &portablepython.DatabaseSettlement{Outcome: portablepython.DatabasePublished}, &pythonruntime.SettlementReport{}
		want, saved := map[string][]string{}, int64(0)
		for i, name := range names {
			if chosen&(1<<i) == 0 {
				continue
			}
			parts[name].add(ds, files, name)
			if fact := parts[name].fact; fact != "" {
				want[fact] = append(want[fact], name)
			} else {
				saved++
			}
		}
		stop := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Databases: ds, Settlement: files}, tools.ToolContext{}, nil)
		if len(want) == 0 {
			if stop != nil {
				t.Fatalf("everything was saved: %+v", stop)
			}
			continue
		}
		if stop == nil || stop.Code != policycode.CommandChangesIncomplete || !stop.NoFallback {
			t.Fatalf("missing %v: %+v", want, stop)
		}
		got := map[string][]string{}
		for fact, value := range stop.Data {
			if list, ok := value.([]string); ok {
				got[fact] = list
			}
		}
		if !maps.EqualFunc(got, want, slices.Equal) || stop.Data["changes_saved"] != saved || stop.Data["program_completed_effects"] != saved+int64(len(want["changes_unmerged"])+len(want["changes_unsaved"])) ||
			stop.Data["program_uncertain_effects"] != int64(len(want["changes_unresolved"])) || stop.Data["program_effects_final"] != (len(want["changes_waiting"]) == 0) {
			t.Fatalf("missing %v, saved %d: %+v", want, saved, stop.Data)
		}
	}
}

// A saved database whose review could not be opened is not a clean success.
func TestAnUndeliveredReviewIsReported(t *testing.T) {
	t.Parallel()
	got := PythonChangesStop(&portablepython.DatabaseSettlement{
		Outcome:      portablepython.DatabasePublished,
		RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Reason: string(shell.Execution)}},
	}, &pythonruntime.SettlementReport{Published: []pythonruntime.PublishedChange{{}}})
	if got == nil || got.Code != policycode.CommandDatabaseStopped || got.Data["database_reason"] != string(shell.Execution) || got.Data["database_commits"] != int64(1) {
		t.Fatalf("stop %+v", got)
	}
}

func TestDatabaseStopHandlesConflictAndUnsupportedShape(t *testing.T) {
	t.Parallel()
	shape := projectpaths.DatabaseStop(shell.Unsupported, &shell.UnsupportedShapeError{
		Reason: shell.ShapeNullableKey,
		Object: "events",
	}, shell.Result{})
	if shape.Code != policycode.CommandDatabaseShapeUnsupported || shape.Data["database_shape_nullable_key"] != true || !slices.Equal(shape.Data["database_objects"].([]string), []string{"events"}) {
		t.Fatalf("unexpected shape stop: %+v", shape)
	}
	conflict := projectpaths.DatabaseStop(shell.Stale, &shell.ConflictError{
		Reason:  shell.ConflictStaleGeneration,
		Objects: []string{"notes"},
	}, shell.Result{})
	if conflict.Code != policycode.CommandDatabaseStopped || conflict.Data["database_conflict"] != true || conflict.Data["database_reason"] != string(shell.Execution) || !slices.Equal(conflict.Data["database_objects"].([]string), []string{"notes"}) {
		t.Fatalf("unexpected conflict stop: %+v", conflict)
	}
}

// Each reason for an edit request that changed nothing leads to one next step.
func TestEditRequestStopNamesOneCause(t *testing.T) {
	t.Parallel()
	causes := []string{"edit_request_stale", "edit_request_unmatched", "edit_request_unproven", "edit_request_closed"}
	for _, tc := range []struct {
		reason    string
		moved     []string
		saved     []string
		unsaved   []string
		unmatched []string
		want      string
	}{
		{reason: "source_changed", want: "edit_request_stale"},
		{reason: "destination_changed", want: "edit_request_stale"},
		{reason: "unsafe_rename", moved: []string{"a.go"}, want: "edit_request_stale"},
		{reason: "no_target_matched", want: "edit_request_unmatched"},
		{reason: "unmatched_targets", unmatched: []string{"def-stale"}, want: "edit_request_unmatched"},
		{reason: "unsafe_rename", want: "edit_request_unproven"},
		{reason: "incomplete_inventory", want: "edit_request_unproven"},
		{reason: "overlapping_or_stale", want: "edit_request_unproven"},
		{reason: "plan_already_applied", want: "edit_request_closed"},
		{reason: "source_changed", saved: []string{"a.go"}, unsaved: []string{"b.go"}},
		{reason: "write_failed"},
	} {
		err := &shell.IntentOutcomeError{
			PlanID:           "plan",
			State:            "refused",
			Reason:           tc.reason,
			MovedSources:     tc.moved,
			SavedFiles:       tc.saved,
			UnsavedFiles:     tc.unsaved,
			UnmatchedTargets: tc.unmatched,
		}
		stop := projectpaths.DatabaseStop(shell.EditRequestRefused, errors.Join(err), shell.Result{Commits: []shell.Commit{{}}})
		if stop.Code != policycode.CommandEditRequestRefused || stop.Data["edit_request_plan"] != "plan" || stop.Data["database_commits"] != int64(1) {
			t.Fatalf("%s: %+v", tc.reason, stop)
		}
		if len(tc.saved) > 0 && !slices.Equal(stop.Data["edit_request_saved_files"].([]string), tc.saved) {
			t.Fatalf("saved files not propagated: %+v", stop.Data)
		}
		if len(tc.unsaved) > 0 && !slices.Equal(stop.Data["edit_request_unsaved_files"].([]string), tc.unsaved) {
			t.Fatalf("unsaved files not propagated: %+v", stop.Data)
		}
		if len(tc.unmatched) > 0 && !slices.Equal(stop.Data["edit_request_unmatched_targets"].([]string), tc.unmatched) {
			t.Fatalf("unmatched targets not propagated: %+v", stop.Data)
		}
		for _, cause := range causes {
			if set := stop.Data[cause] == true; set != (cause == tc.want) {
				t.Fatalf("%s with moved files %v: %s = %t, want only %q", tc.reason, tc.moved, cause, set, tc.want)
			}
		}
		if moved, _ := stop.Data["edit_request_moved_files"].([]string); !slices.Equal(moved, tc.moved) {
			t.Fatalf("%s: moved files %v", tc.reason, moved)
		}
	}
}

// A declined file change is answered as one, whether or not the program could
// also have changed a database.
func TestRefusedPythonFileChangeKeepsItsOwnRefusal(t *testing.T) {
	t.Parallel()
	declined := &toolrejection.ChangeRefused{Err: &toolrejection.ToolReject{
		Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": "b.txt"},
	}}
	for name, databases := range map[string]*portablepython.DatabaseSettlement{
		"databases":    {Outcome: portablepython.DatabaseRefused, Reason: portablepython.FileChangeRefusedReason},
		"no databases": nil,
	} {
		t.Run(name, func(t *testing.T) {
			stop := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{
				Databases: databases, Settlement: &pythonruntime.SettlementReport{PartialFailure: declined},
			}, tools.ToolContext{}, nil)
			if stop == nil || stop.Code != policycode.FileChangeApprovalUnavailable || stop.Data["path"] != "b.txt" || stop.Data["program_completed_effects"] != int64(0) {
				t.Fatalf("stop %+v", stop)
			}
		})
	}
}
