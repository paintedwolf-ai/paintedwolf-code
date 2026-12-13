package native

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
)

type recallToolContextKey struct{}

// WithRecallToolContext attaches the invocation's ToolContext to ctx so bound
// record view handlers and TurnReachRecordAuthorizer observe the exact turn.
func WithRecallToolContext(ctx context.Context, tctx tools.ToolContext) context.Context {
	return context.WithValue(ctx, recallToolContextKey{}, tctx)
}

func recallToolContextFrom(ctx context.Context) (tools.ToolContext, bool) {
	tctx, ok := ctx.Value(recallToolContextKey{}).(tools.ToolContext)
	return tctx, ok
}

// TurnReachRecordAuthorizer derives fail-closed per-view authorization from
// the turn's frozen tool reach (Callable or Loadable on the mapped operation).
// Absent, rootless-denied, profile-denied, and loader-less deferred operations
// remain denied; generic recall permission alone never grants a record view.
func TurnReachRecordAuthorizer(reg *recall.RecordRegistry) recall.RecordAuthorizer {
	return func(ctx context.Context, _ recall.Caller, view string) bool {
		if reg == nil {
			return false
		}
		op, ok := reg.OperationForView(view)
		if !ok || op == "" {
			return false
		}
		reach := toolreach.FromContext(ctx)
		if !reach.Known() {
			tctx, hasCtx := recallToolContextFrom(ctx)
			if !hasCtx {
				return false
			}
			if len(tctx.Turn.TurnOfferedToolNames) > 0 || tctx.Turn.TurnToolPlan.Compiled() || len(tctx.Turn.TurnOfferedToolSchemas) > 0 {
				reach = tools.TurnReach(tctx)
			}
		}
		if !reach.Known() {
			return false
		}
		status := reach.Status(op)
		return status == toolreach.Callable || status == toolreach.Loadable
	}
}

// BindRecallRecordViews non-destructively binds the five CT09 stock record
// views to their underlying domain readers registered on reg. Legacy standalone
// reader registrations remain intact for side-by-side parity and CT02 gating.
func BindRecallRecordViews(svc *recall.Service, reg *tools.DefaultRegistry) error {
	if svc == nil {
		return fmt.Errorf("recall service required")
	}
	if reg == nil {
		return fmt.Errorf("tool registry required")
	}
	recordReg := svc.RecordRegistry()
	for view, op := range recordReg.RegisteredViewOperations() {
		if op == "" {
			continue
		}
		viewName := view
		opName := op
		handler := func(ctx context.Context, _ recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			tctx, ok := recallToolContextFrom(ctx)
			if !ok {
				return nil, &recall.ErrRecordUnavailable{View: viewName, Reason: "invocation context is unavailable"}
			}
			raw, err := reg.Run(ctx, opName, maps.Clone(params), tctx)
			if err != nil {
				return nil, err
			}
			data := decodeDomainPayload(raw)
			nextReq := buildCanonicalNextRequest(recordReg, viewName, params, data)
			return &recall.RecordResult{
				View:        viewName,
				Status:      "ok",
				Data:        data,
				NextRequest: nextReq,
			}, nil
		}
		if err := recordReg.BindHandler(viewName, handler); err != nil {
			return err
		}
	}
	return nil
}

func decodeDomainPayload(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return raw
	}
	return decoded
}

func buildCanonicalNextRequest(reg *recall.RecordRegistry, view string, params map[string]any, data any) *recall.RecordContinuation {
	obj, ok := data.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil
	}
	var nextParams map[string]any
	switch view {
	case "source.history":
		if ord, ok := positiveIntField(obj, "next_before_ordinal"); ok {
			nextParams = maps.Clone(params)
			if nextParams == nil {
				nextParams = map[string]any{}
			}
			nextParams["before_ordinal"] = ord
		}
	case "worker.history":
		worker, _ := params["worker"].(string)
		if worker == "" {
			break
		}
		if before, ok := positiveIntField(obj, "before"); ok {
			nextParams = map[string]any{"worker": worker, "before": before}
		} else if beforeRound, ok := positiveIntField(obj, "before_round"); ok {
			nextParams = map[string]any{"worker": worker, "before_round": beforeRound}
		}
		if nextParams != nil {
			if limit, ok := positiveIntField(params, "limit"); ok {
				nextParams["limit"] = limit
			}
		}
	case "shared.findings":
		hasMore, _ := obj["has_more"].(bool)
		if hasMore {
			if nextAfter, ok := nonNegativeIntField(obj, "next_after"); ok {
				nextParams = map[string]any{"findings_after": nextAfter}
			}
		}
	case "workflow.review":
		cursor, _ := obj["next_cursor"].(string)
		if strings.TrimSpace(cursor) != "" {
			nextParams = map[string]any{"view": params["view"], "cursor": cursor}
			if asg, ok := params["assignment_id"].(string); ok && strings.TrimSpace(asg) != "" {
				nextParams["assignment_id"] = asg
			}
		}
	}
	if nextParams == nil {
		return nil
	}
	cont, err := reg.CanonicalNextRequest(view, nextParams)
	if err != nil {
		return nil
	}
	return cont
}

func positiveIntField(m map[string]any, key string) (int, bool) {
	v, ok := nonNegativeIntField(m, key)
	return v, ok && v > 0
}

func nonNegativeIntField(m map[string]any, key string) (int, bool) {
	raw, exists := m[key]
	if !exists {
		return 0, false
	}
	n, ok := strictIntArg(raw)
	return n, ok && n >= 0
}
