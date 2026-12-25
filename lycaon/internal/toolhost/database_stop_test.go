package toolhost

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	stop := DatabaseStop(shell.RecordsNotAvailable, err, shell.Result{})
	if stop.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_NOT_AVAILABLE", stop.Code)
	}
	if stop.Data["database_relation"] != "observations" ||
		stop.Data["records_kind"] != "session" ||
		stop.Data["records_reader"] != "coordinator" ||
		stop.Data["records_scope"] != "project" ||
		stop.Data["database_statement"] != int64(2) {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
	}
	if got := databaseGuestRefusal(err); got != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_NOT_AVAILABLE", got)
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
	stop := DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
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
	if got := databaseGuestRefusal(cause); got != "COMMAND_RECORDS_COPY_REFUSED" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_COPY_REFUSED", got)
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
		in    *portablepython.DatabaseSettlement
		code  policycode.Code
		flags []string
	}{
		"changed by another": {refused("stale_generation", false), policycode.CommandDatabaseStopped, []string{"database_conflict"}},
		"review open":        {refused(string(shell.ReviewDenied), true), policycode.CommandDatabaseStopped, []string{"database_denied", "database_review"}},
		"review denied":      {refused(string(shell.ReviewDenied), false), policycode.CommandDatabaseStopped, []string{"database_denied"}},
		"unsupported shape":  {shape, policycode.CommandDatabaseShapeUnsupported, []string{"database_shape_nullable_key"}},
		"limit":              {refused(string(shell.BudgetExceeded), false), policycode.CommandDatabaseStopped, []string{"database_limit"}},
		"recovery":           {refused(string(shell.Recovery), false), policycode.CommandDatabaseStateUnverified, []string{"database_recovery"}},
		"unfinished program": {&portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3}, policycode.CommandDatabaseStopped, []string{"database_discarded"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := PythonChangesStop(tc.in, nil)
			if got == nil || got.Code != tc.code || !got.NoFallback || got.Data["program_completed_effects"] != int64(0) || got.Data["program_effects_final"] != true {
				t.Fatalf("stop %+v, want %s", got, tc.code)
			}
			var flags []string
			for key, value := range got.Data {
				if value == true && key != "program_effects_final" {
					flags = append(flags, key)
				}
			}
			if slices.Sort(flags); !slices.Equal(flags, tc.flags) {
				t.Errorf("reasons %v, want %v", flags, tc.flags)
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
	if got == nil || got.Code != policycode.CommandDatabaseStopped || got.Data["database_execution"] != true || got.Data["database_commits"] != int64(1) {
		t.Fatalf("stop %+v", got)
	}
}

func TestDatabaseStopHandlesConflictAndUnsupportedShape(t *testing.T) {
	t.Parallel()
	shape := DatabaseStop(shell.Unsupported, &shell.UnsupportedShapeError{
		Reason: shell.ShapeNullableKey,
		Object: "events",
	}, shell.Result{})
	if shape.Code != policycode.CommandDatabaseShapeUnsupported || shape.Data["database_shape_nullable_key"] != true || !slices.Equal(shape.Data["database_objects"].([]string), []string{"events"}) {
		t.Fatalf("unexpected shape stop: %+v", shape)
	}
	conflict := DatabaseStop(shell.Stale, &shell.ConflictError{
		Reason:  shell.ConflictStaleGeneration,
		Objects: []string{"notes"},
	}, shell.Result{})
	if conflict.Code != policycode.CommandDatabaseStopped || conflict.Data["database_conflict"] != true || conflict.Data["database_kind"] != shell.ConflictStaleGeneration || !slices.Equal(conflict.Data["database_objects"].([]string), []string{"notes"}) {
		t.Fatalf("unexpected conflict stop: %+v", conflict)
	}
}

// Each reason for an edit request that changed nothing leads to one next step.
func TestEditRequestStopNamesOneCause(t *testing.T) {
	t.Parallel()
	causes := []string{"edit_request_stale", "edit_request_unmatched", "edit_request_unproven", "edit_request_closed"}
	for _, tc := range []struct {
		reason string
		moved  []string
		want   string
	}{
		{reason: "source_changed", want: "edit_request_stale"},
		{reason: "destination_changed", want: "edit_request_stale"},
		{reason: "unsafe_rename", moved: []string{"a.go"}, want: "edit_request_stale"},
		{reason: "no_target_matched", want: "edit_request_unmatched"},
		{reason: "unsafe_rename", want: "edit_request_unproven"},
		{reason: "incomplete_inventory", want: "edit_request_unproven"},
		{reason: "overlapping_or_stale", want: "edit_request_unproven"},
		{reason: "plan_already_applied", want: "edit_request_closed"},
		{reason: "write_failed"},
	} {
		err := &shell.IntentOutcomeError{PlanID: "plan", State: "refused", Reason: tc.reason, MovedSources: tc.moved}
		stop := DatabaseStop(shell.EditRefused, errors.Join(err), shell.Result{Commits: []shell.Commit{{}}})
		if stop.Code != policycode.CommandEditRequestRefused || stop.Data["edit_request_plan"] != "plan" || stop.Data["database_commits"] != int64(1) {
			t.Fatalf("%s: %+v", tc.reason, stop)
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
