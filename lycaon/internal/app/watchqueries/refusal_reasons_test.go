package watchqueries

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// Each reason not to watch a query comes out of a query that a session can
// write, except the ones that a query alone cannot cause, and carries the facts
// that its words name.
func TestEveryQueryRefusalHasARealProducer(t *testing.T) {
	type question struct {
		request sqlshape.AnalyzeRequest
		facts   map[string]any
	}
	ask := func(sql string, facts map[string]any) question {
		return question{sqlshape.AnalyzeRequest{SQL: sql}, facts}
	}
	inRecords := func(sql string, facts map[string]any) question {
		return question{sqlshape.AnalyzeRequest{SQL: sql, Database: "$db/records.db"}, facts}
	}
	occurrences := func(sql string, since sqlshape.Since, facts map[string]any) question {
		return question{sqlshape.AnalyzeRequest{SQL: sql, Mode: sqlshape.ModeOccurrence, Since: since}, facts}
	}
	about := func(relation string) map[string]any { return map[string]any{"watch_relation": relation} }
	questions := map[watchcommand.QueryRefusal]question{
		watchcommand.QueryInvalidSQL:            ask("SELECT (id FROM tasks", nil),
		watchcommand.QueryUnknownObject:         ask("SELECT nme FROM tasks WHERE kind = 'worker'", nil),
		watchcommand.QueryWrites:                ask("DELETE FROM tasks", nil),
		watchcommand.QueryNoChangeSource:        ask("SELECT 1", nil),
		watchcommand.QueryRelationFeedsDelivery: ask("SELECT count(*) FROM messages", about("messages")),
		watchcommand.QueryKindRequired:          ask("SELECT id FROM tasks", about("tasks")),
		watchcommand.QueryKindUnread:            ask("SELECT (SELECT id FROM tasks WHERE kind = 'worker')", about("tasks")),
		watchcommand.QueryColumnNotApplicable:   ask("SELECT seq FROM events WHERE kind = 'decision_opened' AND task_outcome = 'x'", map[string]any{"watch_relation": "events", "watch_column": "task_outcome", "watch_kind": "decision_opened"}),
		watchcommand.QueryTargetUnbound:         ask("SELECT id FROM tasks WHERE id = 'absent'", about("tasks")),
		watchcommand.QueryNondeterministic:      ask("SELECT random() FROM tasks WHERE kind = 'worker'", map[string]any{"watch_function": "random"}),
		watchcommand.QueryClockDependent:        ask("SELECT id FROM tasks WHERE kind = 'worker' AND id > CURRENT_TIMESTAMP", map[string]any{"watch_function": "current_timestamp"}),
		watchcommand.QueryTimeShape:             ask("SELECT ms FROM elapsed WHERE ms = 5", map[string]any{"watch_relation": "elapsed", "watch_column": "ms"}),
		watchcommand.QueryCalendarShape:         occurrences("SELECT date FROM calendar", "", map[string]any{"watch_times_limit": sqlshape.MaxGeneratedTimes}),
		watchcommand.QueryNeverDue:              occurrences("SELECT date FROM calendar WHERE time = '09:00' AND date = '2026-02-30'", "", map[string]any{"watch_until": nil}),
		watchcommand.QueryOccurrenceSource:      occurrences("SELECT id FROM tasks WHERE kind = 'worker'", "", about("tasks")),
		watchcommand.QuerySinceUnsupported:      occurrences("SELECT date FROM calendar WHERE time = '09:00'", sqlshape.SinceRetained, map[string]any{"watch_since_options": nil}),
		watchcommand.QueryOccurrenceShape:       occurrences("SELECT seq FROM events WHERE kind = 'decision_opened' ORDER BY seq", "", nil),
		watchcommand.QueryOrderSensitive:        ask("SELECT group_concat(id) FROM tasks WHERE kind = 'worker'", map[string]any{"watch_function": "group_concat"}),
		watchcommand.QuerySubqueryRows:          inRecords("SELECT (SELECT finding_id FROM shared_findings)", map[string]any{"watch_column": "finding_id"}),
		watchcommand.QueryUnreadRows:            inRecords("SELECT count(*) FROM (shared_findings a JOIN shared_findings b ON a.finding_id = b.finding_id)", nil),
		watchcommand.QueryUnprovable:            ask("SELECT date(id) FROM tasks WHERE kind = 'worker'", map[string]any{"watch_function": "date"}),
		watchcommand.QueryUnstableOrder:         {sqlshape.AnalyzeRequest{SQL: "SELECT id FROM tasks WHERE kind = 'worker' ORDER BY state LIMIT 1", Mode: sqlshape.ModeChange}, nil},
		watchcommand.QueryTransitionKey:         {sqlshape.AnalyzeRequest{SQL: "SELECT id FROM tasks WHERE kind = 'worker'", Mode: sqlshape.ModeChange, Keys: []string{"state"}}, map[string]any{"watch_column": "state"}},
		watchcommand.QueryParameters:            ask("SELECT id FROM tasks WHERE kind = 'worker' AND id = ?", map[string]any{"watch_parameters_needed": 1, "watch_parameters_given": 0}),
	}
	// These need another database, a table or a limit, or no query at all.
	elsewhere := []watchcommand.QueryRefusal{
		watchcommand.QueryRelationHistory, watchcommand.QueryRelationHostOperation, watchcommand.QueryRelationWithheld,
		watchcommand.QueryRelationUndeclared, watchcommand.QueryUnknownDatabase, watchcommand.QueryFilterRequired, watchcommand.QueryQueryFails,
		watchcommand.QuerySnapshotScopedID, watchcommand.QueryUndeclaredFunction,
		watchcommand.QueryOther, watchcommand.QueryBudget, watchcommand.QueryRecordsUnavailable, watchcommand.QueryWatchesUnavailable,
	}
	covered := append(slices.Collect(maps.Keys(questions)), elsewhere...)
	slices.Sort(covered)
	every := watchcommand.AllQueryRefusalValues()
	slices.Sort(every)
	if !slices.Equal(covered, every) {
		t.Fatalf("questions for %v, want each of %v once", covered, every)
	}
	f := newWatchEngineFixture(t)
	records := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	for reason, question := range questions {
		var refusal *sqlshape.Refusal
		if question.request.Database == "" {
			_, refusal = f.register(t, queryengine.RegisterInput{WatchID: string(reason), Request: question.request})
		} else {
			_, refusal = records.admit(t, question.request)
		}
		rejection, ok := errors.AsType[*toolrejection.ToolReject](watchcommand.Refused(t.Context(), "wait", refusal, nil))
		if !ok || rejection.Code != policycode.WatchQueryUnwatchable || rejection.Data["reason"] != string(reason) {
			t.Errorf("%s: refused with %+v: %+v", reason, refusal, rejection)
			continue
		}
		for fact, want := range question.facts {
			if got := rejection.Data[fact]; got == nil || want != nil && got != want {
				t.Errorf("%s: %s is %v, want %v", reason, fact, got, want)
			}
		}
	}
}
