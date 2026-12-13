package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolscope"
)

type recallToolContextKey struct{}

// DomainReaderFunc is the domain-service reader signature independent of
// executable legacy tool registrations.
type DomainReaderFunc = tools.ToolHandler

// DomainViewBindings binds recall record views directly to domain-service
// readers without depending on executable legacy tool names.
type DomainViewBindings struct {
	HeldCall       DomainReaderFunc
	SourceHistory  DomainReaderFunc
	WorkerHistory  DomainReaderFunc
	SharedFindings DomainReaderFunc
	WorkflowReview DomainReaderFunc
	ScanList       DomainReaderFunc
	ScanSummary    DomainReaderFunc
	ScanFindings   DomainReaderFunc
	ScanCompare    DomainReaderFunc
}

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
// the strict intersection of the turn's frozen tool reach, root posture, and
// translated legacy recall policy. Unknown turn reach always fails closed.
// Live executable operations must be Callable on the active turn; retired
// operations require Callable recall plus an explicit translated view grant
// and root availability when required.
func TurnReachRecordAuthorizer(reg *recall.RecordRegistry) recall.RecordAuthorizer {
	return func(ctx context.Context, _ recall.Caller, view string) bool {
		if reg == nil {
			return false
		}
		op, ok := reg.OperationForView(view)
		if !ok || op == "" {
			return false
		}
		tctx, hasCtx := recallToolContextFrom(ctx)
		if hasCtx && tctx.Turn.RecallExplicitlyDenied {
			return false
		}
		reach := toolreach.FromContext(ctx)
		if !reach.Known() && hasCtx {
			if len(tctx.Turn.TurnOfferedToolNames) > 0 || tctx.Turn.TurnToolPlan.Compiled() || len(tctx.Turn.TurnOfferedToolSchemas) > 0 {
				reach = tools.TurnReach(tctx)
			}
		}
		if !reach.Known() {
			return false
		}
		if hasCtx && tctx.Turn.RecallViewDenies[view] {
			return false
		}
		if hasCtx && tctx.Turn.TurnRootCountKnown && tctx.Turn.TurnRootCount == 0 && toolscope.RequiresProjectRoots(op) {
			return false
		}
		if isLiveOperation(op) {
			if reach.Status(op) != toolreach.Callable {
				return false
			}
			if hasCtx && (len(tctx.Turn.RecallViewGrants) > 0 || len(tctx.Turn.RecallViewDenies) > 0 || tctx.Turn.RecallRecordOnly) {
				if reach.Status(recall.ToolName) != toolreach.Callable {
					return false
				}
				decision := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
					RecallAllowed:          !tctx.Turn.RecallRecordOnly && reach.Status(recall.ToolName) == toolreach.Callable,
					RecallExplicitlyDenied: tctx.Turn.RecallExplicitlyDenied,
					OperationGrants:        map[string]bool{op: true},
					ViewDenies:             tctx.Turn.RecallViewDenies,
				})
				return decision.AuthorizedViews[view]
			}
			return true
		}
		if !hasCtx || reach.Status(recall.ToolName) != toolreach.Callable {
			return false
		}
		// Retired views that require project roots fail closed on both missing
		// root authority (TurnRootCountKnown == false) and known zero roots.
		if toolscope.RequiresProjectRoots(op) && (!tctx.Turn.TurnRootCountKnown || tctx.Turn.TurnRootCount <= 0) {
			return false
		}
		viewGrants := tctx.Turn.RecallViewGrants
		if len(viewGrants) == 0 && len(tctx.Turn.TurnRecallViews) > 0 {
			viewGrants = make(map[string]bool, len(tctx.Turn.TurnRecallViews))
			for _, v := range tctx.Turn.TurnRecallViews {
				viewGrants[v] = true
			}
		}
		decision := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
			RecallAllowed:          !tctx.Turn.RecallRecordOnly && reach.Status(recall.ToolName) == toolreach.Callable,
			RecallExplicitlyDenied: tctx.Turn.RecallExplicitlyDenied,
			ViewGrants:             viewGrants,
			ViewDenies:             tctx.Turn.RecallViewDenies,
		})
		return decision.AuthorizedViews[view]
	}
}

func isLiveOperation(op string) bool {
	if _, live := toolcontract.Lookup(op); live {
		return true
	}
	return toolcontract.IsCommandOperation(op)
}

// BindRecallDomainViews binds recall record views directly to domain-service
// readers independent of legacy standalone tool registrations.
func BindRecallDomainViews(svc *recall.Service, bindings DomainViewBindings) error {
	if svc == nil {
		return fmt.Errorf("recall service required")
	}
	recordReg := svc.RecordRegistry()
	readers := map[string]DomainReaderFunc{
		"held.call":       bindings.HeldCall,
		"source.history":  bindings.SourceHistory,
		"worker.history":  bindings.WorkerHistory,
		"shared.findings": bindings.SharedFindings,
		"workflow.review": bindings.WorkflowReview,
		"scan.list":       bindings.ScanList,
		"scan.summary":    bindings.ScanSummary,
		"scan.findings":   bindings.ScanFindings,
		"scan.compare":    bindings.ScanCompare,
	}
	for viewName, reader := range readers {
		if reader == nil {
			continue
		}
		view := viewName
		fn := reader
		handler := func(ctx context.Context, _ recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			tctx, ok := recallToolContextFrom(ctx)
			if !ok {
				return nil, &recall.ErrRecordUnavailable{View: view, Reason: "invocation context is unavailable"}
			}
			raw, err := fn(ctx, maps.Clone(params), tctx)
			if err != nil {
				return nil, err
			}
			data := decodeDomainPayload(raw)
			nextReq, nextReqs := buildCanonicalNextRequests(recordReg, view, params, data)
			return &recall.RecordResult{
				View:         view,
				Status:       "ok",
				Data:         data,
				NextRequest:  nextReq,
				NextRequests: nextReqs,
			}, nil
		}
		if err := recordReg.BindHandler(view, handler); err != nil {
			return err
		}
	}
	return nil
}

// BindRecallRecordViews temporarily delegates the five CT09 stock record views
// through reg while legacy standalone readers remain registered for CT02
// gating and A10 side-by-side parity.
func BindRecallRecordViews(svc *recall.Service, reg *tools.DefaultRegistry) error {
	if reg == nil {
		return fmt.Errorf("tool registry required")
	}
	delegate := func(op string) DomainReaderFunc {
		return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			return reg.Run(ctx, op, args, tctx)
		}
	}
	return BindRecallDomainViews(svc, DomainViewBindings{
		HeldCall:       delegate("held_result"),
		SourceHistory:  delegate("source_history"),
		WorkerHistory:  delegate("worker_history"),
		SharedFindings: delegate("read_findings"),
		WorkflowReview: delegate("read_review"),
		ScanList:       delegate("scan_list"),
		ScanSummary:    delegate("scan_summary"),
		ScanFindings:   delegate("scan_query"),
		ScanCompare:    delegate("scan_compare"),
	})
}

func decodeDomainPayload(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return raw
	}
	if _, err := dec.Token(); err != io.EOF {
		return raw
	}
	return decoded
}

func buildCanonicalNextRequests(reg *recall.RecordRegistry, view string, params map[string]any, data any) (*recall.RecordContinuation, map[string]*recall.RecordContinuation) {
	obj, ok := data.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil, nil
	}
	if view == "worker.history" {
		return buildWorkerHistoryContinuations(reg, params, obj)
	}
	var nextParams map[string]any
	switch view {
	case "source.history":
		if ord, ok := positiveInt64Field(obj, "next_before_ordinal"); ok {
			nextParams = maps.Clone(params)
			if nextParams == nil {
				nextParams = map[string]any{}
			}
			nextParams["before_ordinal"] = ord
		}
	case "shared.findings":
		hasMore, _ := obj["has_more"].(bool)
		if hasMore {
			if nextAfter, ok := nonNegativeInt64Field(obj, "next_after"); ok {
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
	case "scan.findings":
		if nextOff, ok := positiveInt64Field(obj, "next_offset"); ok {
			nextParams = maps.Clone(params)
			if nextParams == nil {
				nextParams = map[string]any{}
			}
			nextParams["offset"] = nextOff
			delete(nextParams, "cursor")
			if invRev, ok := obj["inventory_revision"].(string); ok && strings.TrimSpace(invRev) != "" {
				if subview, _ := nextParams["view"].(string); subview == "groups" || subview == "accounting" {
					nextParams["inventory_revision"] = invRev
				}
			}
		} else if cursor, _ := obj["next_cursor"].(string); strings.TrimSpace(cursor) != "" {
			nextParams = maps.Clone(params)
			if nextParams == nil {
				nextParams = map[string]any{}
			}
			nextParams["cursor"] = cursor
			delete(nextParams, "offset")
		}
	}
	if nextParams == nil {
		return nil, nil
	}
	cont, err := reg.CanonicalNextRequest(view, nextParams)
	if err != nil {
		return nil, nil
	}
	return cont, nil
}

// buildWorkerHistoryContinuations preserves independent before (messages) and
// before_round (rounds) cursors so callers can traverse both dimensions without
// discarding either cursor or repeating rows.
func buildWorkerHistoryContinuations(reg *recall.RecordRegistry, params, obj map[string]any) (*recall.RecordContinuation, map[string]*recall.RecordContinuation) {
	worker, _ := params["worker"].(string)
	if strings.TrimSpace(worker) == "" {
		return nil, nil
	}
	limit, hasLimit := positiveInt64Field(params, "limit")
	makeCont := func(cursorKey string, cursorVal int64) *recall.RecordContinuation {
		p := map[string]any{"worker": worker, cursorKey: cursorVal}
		if hasLimit {
			p["limit"] = limit
		}
		cont, err := reg.CanonicalNextRequest("worker.history", p)
		if err != nil {
			return nil
		}
		return cont
	}

	var msgCont, roundCont *recall.RecordContinuation
	if before, ok := positiveInt64Field(obj, "before"); ok {
		msgCont = makeCont("before", before)
	}
	if beforeRound, ok := positiveInt64Field(obj, "before_round"); ok {
		roundCont = makeCont("before_round", beforeRound)
	}
	if msgCont == nil && roundCont == nil {
		return nil, nil
	}
	if msgCont != nil && roundCont != nil {
		both := map[string]*recall.RecordContinuation{
			"messages": msgCont,
			"rounds":   roundCont,
		}
		if _, requestedRound := params["before_round"]; requestedRound {
			if _, requestedMsg := params["before"]; !requestedMsg {
				return roundCont, both
			}
		}
		return msgCont, both
	}
	if msgCont != nil {
		return msgCont, nil
	}
	return roundCont, nil
}

func positiveInt64Field(m map[string]any, key string) (int64, bool) {
	v, ok := nonNegativeInt64Field(m, key)
	return v, ok && v > 0
}

func nonNegativeInt64Field(m map[string]any, key string) (int64, bool) {
	raw, exists := m[key]
	if !exists {
		return 0, false
	}
	n, ok := strictInt64Arg(raw)
	return n, ok && n >= 0
}
