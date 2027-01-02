package projectpaths

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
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
		stop.Data["records_scope"] != "project" {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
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
}

func TestDatabaseStopNamesTheFiltersThatHelp(t *testing.T) {
	limit := func(filters ...string) error {
		return &recordrelations.WorkLimitError{Relation: "git_commit_files", NarrowBy: filters, Err: graph.ErrLimit}
	}
	stop := DatabaseStop(shell.BudgetExceeded, limit("sha", "path"), shell.Result{})
	filters, _ := stop.Data["database_limit_filters"].([]string)
	if stop.Data["database_reason"] != string(shell.BudgetExceeded) || stop.Data["database_limit_relation"] != "git_commit_files" || !slices.Equal(filters, []string{"sha", "path"}) {
		t.Fatalf("limit facts %v", stop.Data)
	}
	if _, set := DatabaseStop(shell.BudgetExceeded, limit(), shell.Result{}).Data["database_limit_relation"]; set {
		t.Fatal("a read already filtered by every helpful column was told to filter")
	}
}

// The host explains each reason it declares for refusing a change by one fact,
// or names the column that it owns.
func TestEveryRefusedChangeIsExplained(t *testing.T) {
	reasons, err := enumvalues.Of[recordrelations.WriteRefusalReason]()
	testutil.FailErr(t, "declared reasons", err)
	planReasons, err := enumvalues.Of[progress.WriteRefusalReason]()
	testutil.FailErr(t, "declared reasons of the plan", err)
	for _, reason := range planReasons {
		reasons = append(reasons, recordrelations.WriteRefusalReason(reason))
	}
	for _, reason := range reasons {
		if reason == recordrelations.ReasonHostOwnedColumn {
			continue
		}
		stop := DatabaseStop(shell.PlanInvalid, &recordrelations.RequestInvalidError{Table: "workers", Reason: string(reason)}, shell.Result{})
		var facts []string
		for name := range stop.Data {
			if strings.HasPrefix(name, "change_") {
				facts = append(facts, name)
			}
		}
		if len(facts) != 1 {
			t.Errorf("%s is explained by %q", reason, facts)
		}
	}
}

func TestDatabaseStopNamesRefusedFunction(t *testing.T) {
	err := shell.CheckCanRun(t.Context(), []string{"sqlite3", "-readonly", recordrelations.RecordsName, "SELECT load_extension('x') FROM plan"}, recordrelations.Reach{}, shell.TurnWrites{})
	if err == nil {
		t.Fatal("expected load_extension to be refused")
	}
	stop := DatabaseStop(shell.Admission, err, shell.Result{Status: 1})
	if stop.Code != policycode.CommandDatabaseStopped || stop.Data["database_reason"] != string(shell.Admission) {
		t.Fatalf("stop = code=%s data=%+v", stop.Code, stop.Data)
	}
	if stop.Data["database_refused_function"] != "`load_extension`" {
		t.Fatalf("database_refused_function = %v, want `load_extension`", stop.Data["database_refused_function"])
	}
}
