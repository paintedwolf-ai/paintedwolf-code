package promptrender

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// watchRefusal is one state in which wait or subscribe ends without a result.
type watchRefusal struct {
	name      string
	rejection *toolrejection.ToolReject
	// names are the values of this state that its text has to name.
	names []string
}

// queryRefusals holds each reason not to watch a query, with and without the
// facts that change its text.
func queryRefusals() map[watchcommand.QueryRefusal][]sqlshape.Refusal {
	const relation, column, function = "probe_relation", "probe_column", "probe_function"
	relationReason := func(reason sqlshape.NonWatchableReason) []sqlshape.Refusal {
		return []sqlshape.Refusal{{Reason: sqlshape.RefusalRelationNotWatchable, Relation: relation, CatalogReason: reason}}
	}
	return map[watchcommand.QueryRefusal][]sqlshape.Refusal{
		watchcommand.QueryInvalidSQL:            {{Reason: sqlshape.RefusalInvalidSQL}},
		watchcommand.QueryUnknownObject:         {{Reason: sqlshape.RefusalUnknownObject}},
		watchcommand.QueryUnknownDatabase:       {{Reason: sqlshape.RefusalUnknownDatabase}},
		watchcommand.QueryFilterRequired:        {{Reason: sqlshape.RefusalFilterRequired, Relation: relation, Column: column}},
		watchcommand.QueryQueryFails:            {{Reason: sqlshape.RefusalQueryFails, SQLError: "probe_error"}},
		watchcommand.QueryWrites:                {{Reason: sqlshape.RefusalWrites}},
		watchcommand.QueryNoChangeSource:        {{Reason: sqlshape.RefusalNoChangeSource}},
		watchcommand.QueryRelationHistory:       relationReason(sqlshape.NonWatchableHistory),
		watchcommand.QueryRelationFeedsDelivery: relationReason(sqlshape.NonWatchableFeedsDelivery),
		watchcommand.QueryRelationHostOperation: relationReason(sqlshape.NonWatchableHostOperation),
		watchcommand.QueryRelationWithheld:      relationReason(sqlshape.NonWatchableWithheld),
		watchcommand.QueryRelationUndeclared:    relationReason(sqlshape.NonWatchableUndeclared),
		watchcommand.QueryKindRequired:          {{Reason: sqlshape.RefusalKindRequired, Relation: relation}, {Reason: sqlshape.RefusalKindRequired, Relation: relation, Kind: "probe_kind"}},
		watchcommand.QueryKindUnread:            {{Reason: sqlshape.RefusalKindUnread, Relation: relation}},
		watchcommand.QueryColumnNotApplicable:   {{Reason: sqlshape.RefusalColumnNotApplicable, Relation: relation, Column: column, Kind: "probe_kind"}},
		watchcommand.QueryTargetUnbound:         {{Reason: sqlshape.RefusalTargetUnbound, Relation: relation}},
		watchcommand.QuerySnapshotScopedID:      {{Reason: sqlshape.RefusalSnapshotScopedID, Relation: relation, Column: column}},
		watchcommand.QueryUndeclaredFunction:    {{Reason: sqlshape.RefusalUndeclaredFunction, Function: function}},
		watchcommand.QueryNondeterministic:      {{Reason: sqlshape.RefusalNondeterministic, Function: function}},
		watchcommand.QueryClockDependent:        {{Reason: sqlshape.RefusalClockDependent}, {Reason: sqlshape.RefusalClockDependent, Function: function}},
		watchcommand.QueryTimeShape:             {{Reason: sqlshape.RefusalTimeShape}, {Reason: sqlshape.RefusalTimeShape, Column: column}},
		watchcommand.QueryCalendarShape:         {{Reason: sqlshape.RefusalTimeShape, Relation: "calendar"}},
		watchcommand.QueryNeverDue:              {{Reason: sqlshape.RefusalNeverDue, Until: "2031-02-03T04:05:06Z"}},
		watchcommand.QueryOccurrenceSource:      {{Reason: sqlshape.RefusalOccurrenceSource, Relation: relation}},
		watchcommand.QuerySinceUnsupported:      {{Reason: sqlshape.RefusalSinceUnsupported, Relation: relation, SinceOptions: []sqlshape.Since{sqlshape.SinceStart}}},
		watchcommand.QueryOccurrenceShape:       {{Reason: sqlshape.RefusalOccurrenceShape}},
		watchcommand.QueryOrderSensitive:        {{Reason: sqlshape.RefusalOrderSensitive}, {Reason: sqlshape.RefusalOrderSensitive, Column: column}, {Reason: sqlshape.RefusalOrderSensitive, Function: function}},
		watchcommand.QuerySubqueryRows:          {{Reason: sqlshape.RefusalSubqueryRows}, {Reason: sqlshape.RefusalSubqueryRows, Column: column}},
		watchcommand.QueryUnreadRows:            {{Reason: sqlshape.RefusalUnreadRows}},
		watchcommand.QueryUnprovable:            {{Reason: sqlshape.RefusalUnprovable}, {Reason: sqlshape.RefusalUnprovable, Function: function}},
		watchcommand.QueryUnstableOrder:         {{Reason: sqlshape.RefusalUnstableOrder}},
		watchcommand.QueryTransitionKey:         {{Reason: sqlshape.RefusalTransitionKey}, {Reason: sqlshape.RefusalTransitionKey, Column: column}},
		watchcommand.QueryParameters:            {{Reason: sqlshape.RefusalParameters, ExpectedParams: 7, GotParams: 3}, {Reason: sqlshape.RefusalParameters, ExpectedParams: 7}},
		watchcommand.QueryOther:                 {{Reason: sqlshape.RefusalRelationRemoved}},
		watchcommand.QueryBudget:                {{Reason: sqlshape.RefusalBudget, Limit: "probe_limit"}},
		watchcommand.QueryRecordsUnavailable:    {{Reason: sqlshape.RefusalRecordsUnavailable}, {Reason: sqlshape.RefusalRecordsUnavailable, Relation: relation}},
	}
}

func watchRefusals(ctx context.Context) ([]watchRefusal, error) {
	var out []watchRefusal
	add := func(name string, err error, names ...string) error {
		rejection, ok := errors.AsType[*toolrejection.ToolReject](err)
		if !ok {
			return fmt.Errorf("watch/%s: refused with %w", name, err)
		}
		out = append(out, watchRefusal{name: name, rejection: rejection, names: names})
		return nil
	}
	queries := queryRefusals()
	for _, reason := range watchcommand.AllQueryRefusalValues() {
		if reason == watchcommand.QueryWatchesUnavailable {
			_, err := watchcommand.Builtins{}.Wait(ctx, queryengine.ParsedBuiltin{}, nil, 0, commandprogram.Streams{})
			if err := add(string(reason), err); err != nil {
				return nil, err
			}
			continue
		}
		if len(queries[reason]) == 0 {
			return nil, fmt.Errorf("watch/%s: no refusal has this reason", reason)
		}
		for i, refusal := range queries[reason] {
			var names []string
			for _, name := range []string{refusal.Column, refusal.Kind, refusal.Function, refusal.SQLError, refusal.Until, refusal.Limit} {
				if name != "" {
					names = append(names, name)
				}
			}
			if refusal.Relation != "" && reason != watchcommand.QueryTimeShape {
				names = append(names, refusal.Relation)
			}
			for _, option := range refusal.SinceOptions {
				names = append(names, string(option))
			}
			if refusal.ExpectedParams != 0 {
				names = append(names, fmt.Sprint(refusal.ExpectedParams), fmt.Sprint(refusal.GotParams))
			}
			if err := add(fmt.Sprintf("%s/%d", reason, i), watchcommand.Refused(ctx, "wait", &refusal, nil), names...); err != nil {
				return nil, err
			}
			if got := out[len(out)-1].rejection.Data["reason"]; got != string(reason) {
				return nil, fmt.Errorf("watch/%s: the refusal says %v", reason, got)
			}
		}
	}
	const handle = "w_probe"
	for _, end := range queryengine.AllTerminalReasonValues() {
		if err := add("drained/"+string(end), toolrejection.RejectInvalidArguments(policycode.WaitHandleDrained, map[string]any{"command": "wait", "handle": handle, "watch_end": string(end)}), handle); err != nil {
			return nil, err
		}
	}
	for _, unknown := range []bool{false, true} {
		if err := add(fmt.Sprintf("unreadable/%v", unknown), toolrejection.RejectInvalidArguments(policycode.WatchResultUnreadable, map[string]any{"command": "wait", "handle": handle, "watch_permission_unknown": unknown}), handle); err != nil {
			return nil, err
		}
	}
	return out, add("full", toolrejection.RejectInvalidArguments(policycode.WatchSubscriptionsFull, map[string]any{
		"maximum": queryengine.MaxLiveSubscriptions, "watch_reclaimable_handles": []string{handle},
	}), handle, fmt.Sprint(queryengine.MaxLiveSubscriptions))
}

// runWatchRefusals tells every reader each reason why a wait or a watch ended or
// did not start. The text names the values of its own state, and two states have
// two texts.
func runWatchRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals, err := watchRefusals(ctx)
	if err != nil {
		return err
	}
	callable := 0
	for _, cell := range cells {
		if cell.Reach.Status("command") == toolreach.Callable {
			callable++
		}
	}
	if callable == 0 {
		return errors.New("no cell can call command")
	}
	return runCellSweeps(ctx, cells, sum, func(ctx context.Context, _ int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable {
			return nil
		}
		told := map[string]string{}
		for _, refusal := range refusals {
			label := fmt.Sprintf("watch/%s/%s", refusal.name, cell.Label)
			rejection := *refusal.rejection
			rejection.Data = maps.Clone(rejection.Data)
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &rejection)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != rejection.Code.String() || obs.Historical == "" {
				return fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
			}
			if i := slices.IndexFunc(refusal.names, func(name string) bool { return !strings.Contains(obs.Body, name) }); i >= 0 {
				return fmt.Errorf("%s: the text does not name %s: %s", label, refusal.names[i], obs.Body)
			}
			if other := told[obs.Body]; other != "" {
				return fmt.Errorf("%s: the text is that of %s: %s", label, other, obs.Body)
			}
			told[obs.Body] = refusal.name
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
}
