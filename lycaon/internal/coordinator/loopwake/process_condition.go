package loopwake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func validateCompletionWait(ctx context.Context, loop *WaitSubscriptions, tc tools.ToolContext, args map[string]any, profiles map[string]map[string]bool, conditions []awaitstore.Condition) error {
	if len(conditions) == 0 {
		return fmt.Errorf("until_complete requires process_done or watch_match conditions with exact handles")
	}
	state := loop.loopDeps().ProcessState
	for index, condition := range conditions {
		switch WaitTrigger(condition.Kind) {
		case WaitTriggerProcessDone:
			if state == nil {
				return fmt.Errorf("process state is unavailable")
			}
			if len(condition.Handles) == 0 {
				return fmt.Errorf("until_complete requires process_done or watch_match conditions with exact handles")
			}
			for _, handle := range condition.Handles {
				if known, _ := state(tc.Identity.SessionID, handle); !known {
					return completionHandleError(ctx, loop, tc, args, profiles, index, handle)
				}
			}
		case watch.ConditionWatchMatch:
			if len(condition.Handles) == 0 {
				return fmt.Errorf("until_complete requires process_done or watch_match conditions with exact handles")
			}
		default:
			return fmt.Errorf("until_complete requires process_done or watch_match conditions with exact handles")
		}
	}
	return nil
}

func processDisplaySubject(loop *WaitSubscriptions, sessionID string, handles []string) string {
	subject := loop.loopDeps().ProcessSubject
	if subject == nil {
		return ""
	}
	for _, handle := range handles {
		if line := strings.TrimSpace(subject(sessionID, handle)); line != "" {
			return line
		}
	}
	return ""
}

func completionHandleError(ctx context.Context, loop *WaitSubscriptions, tc tools.ToolContext, args map[string]any, profiles map[string]map[string]bool, index int, handle string) error {
	unavailable := fmt.Errorf("process handle %q is unavailable in this session", handle)
	watches := loop.WatchStore()
	if watches == nil {
		return unavailable
	}
	view, err := watches.Inspect(ctx, watch.Owner{ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, WorkerJobID: tc.Identity.WorkerJobID}, handle)
	if err != nil {
		var unknown *watch.UnknownHandleError
		if errors.As(err, &unknown) {
			return unavailable
		}
		return err
	}
	expires, err := time.Parse(time.RFC3339, view.ExpiresAt)
	if view.Outcome == watch.OutcomeExpired || (view.State == watch.StateLive && err == nil && !expires.After(watches.Clock().Now())) {
		return fmt.Errorf("watch handle %q has expired", handle)
	}
	if view.State != watch.StateLive && view.PendingMatches == 0 {
		return fmt.Errorf("watch handle %q is %s", handle, view.Outcome)
	}
	suggestion := awaitstore.Condition{Kind: watch.ConditionWatchMatch, Handles: []string{handle}}
	if err := validateProfileConditions(tc.Identity.Agent, []awaitstore.Condition{suggestion}, profiles); err != nil {
		return err
	}
	data := map[string]any{"tool": "wait", "argument_schema_tool": "wait", "field": "conditions", "reason": fmt.Sprintf("%q is a watch handle", handle), "available_condition": suggestion}
	// Retain the original reason, citations and other subscriptions. For a mixed
	// list, keep every other handle in the original process subscription.
	if raw, ok := args["conditions"].([]any); ok && index < len(raw) {
		conditions := append([]any(nil), raw...)
		obj, _ := raw[index].(map[string]any)
		handles, _ := ResolveProcessHandlesArgs(obj["handles"])
		var other []string
		for _, h := range handles {
			if h != handle {
				other = append(other, h)
			}
		}
		conditions[index] = map[string]any{"kind": suggestion.Kind, "handles": suggestion.Handles}
		if len(other) > 0 {
			conditions = append(conditions, map[string]any{"kind": string(WaitTriggerProcessDone), "handles": other})
		}
		repaired := maps.Clone(args)
		repaired["conditions"] = conditions
		if body, err := literaljson.Marshal(repaired); err == nil {
			data["replacement_args_json"] = string(body)
		}
	}
	return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: data}
}
