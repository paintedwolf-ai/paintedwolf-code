package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/pkg/api"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Structured reject codes for recall.
const (
	recallHistoryInvalid     = "RECALL_HISTORY_INVALID"
	recallRecordInvalid      = "RECALL_RECORD_INVALID"
	recallWindowInvalid      = "RECALL_WINDOW_INVALID"
	recallQueryInvalid       = "RECALL_QUERY_INVALID"
	recallScopeNotPermitted  = "RECALL_SCOPE_NOT_PERMITTED"
	recallLiveCodeNotInScope = "RECALL_LIVE_CODE_NOT_IN_SCOPE"
	recallUnavailable        = "RECALL_UNAVAILABLE"
)

func runRecall(ctx context.Context, args map[string]any, tctx tools.ToolContext, svc *recall.Service) (string, error) {
	if tctx.Turn.RecallExplicitlyDenied {
		return "", &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: false,
			Data:      map[string]any{"reason": "recall is explicitly denied by profile"},
		}
	}
	if err := recall.ValidateSelectorExclusivity(args); err != nil {
		return "", recallReject(err)
	}
	recordReq, err := recall.ParseAndValidateRecordArgs(args)
	if err != nil {
		return "", recallReject(err)
	}
	if tctx.Turn.RecallRecordOnly && recordReq == nil {
		return "", &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: false,
			Data:      map[string]any{"reason": "recall is restricted to record views"},
		}
	}
	windowReq, err := parseWindowArgs(args)
	if err != nil {
		return "", recallReject(err)
	}
	if recordReq == nil && isRecordOnlyRecallTurn(tctx) {
		return "", &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: false,
			Data:      map[string]any{"reason": "recall is restricted to authorized record views on this surface"},
		}
	}
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" && args["history"] == nil && recordReq == nil {
		return "", &toolrejection.ToolReject{
			Code:      recallQueryInvalid,
			Retryable: true,
			Data:      map[string]any{"reason": "empty query", "recall_allowed_fields": search.DSLFieldAllowlist()},
		}
	}
	widen, err := recall.ParseWiden(stringArgOrEmpty(args, "widen"))
	if err != nil {
		return "", &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: true,
			Data:      map[string]any{"reason": "unknown widen value", "recall_widen_invalid": true},
		}
	}

	saveAs, hasSaveAs, saveErr := tools.SaveAsArg(args)
	if saveErr != nil {
		return "", saveErr
	}
	if hasSaveAs {
		effect, replayed, err := tools.PreflightSaveAs(ctx, tctx, recall.ToolName, saveAs)
		if err != nil {
			return "", err
		}
		if replayed != nil {
			return tools.FormatReplayedSaveAs(replayed)
		}
		saveAs = effect.RelPath
	}
	var history *recallargs.HistoryRequest
	if fields, ok := args["history"].(map[string]any); ok {
		history = &recallargs.HistoryRequest{Format: stringArgOrEmpty(fields, "format"), BodyRunes: intArgOrZero(fields, "body_runes"), Search: stringArgOrEmpty(fields, "search"), AfterOrd: int64(intArgOrZero(fields, "after_ord")),
			ThroughOrd: int64(intArgOrZero(fields, "through_ord")), SourceSeq: int64(intArgOrZero(fields, "source_seq")),
			MessageID: stringArgOrEmpty(fields, "message_id"), Offset: intArgOrZero(fields, "offset")}
	}
	callCtx := WithRecallToolContext(ctx, tctx)
	saveHandled := func() bool { return false }
	if hasSaveAs {
		callCtx, saveHandled = tools.WithSaveAsDispatch(callCtx, saveAs)
	}
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = tools.TurnReach(tctx)
	}
	var reader recall.ReachReader
	if reach.CanRecallReach() && tctx.Turn.TurnRootCountKnown && tctx.Turn.TurnRootCount > 0 {
		reader, _ = tctx.Host.SessionOutputViews.(recall.ReachReader)
	}
	result, err := svc.Answer(callCtx, recall.Request{
		Reach: reader, OutputDir: tctx.Host.SessionOutputDir,
		History:    history,
		Record:     recordReq,
		Window:     windowReq,
		Query:      query,
		Widen:      widen,
		Limit:      intArgOrZero(args, "limit"),
		ExportMode: hasSaveAs && history == nil && recordReq == nil && windowReq == nil,
		Caller: recall.Caller{
			SessionID:       tctx.Identity.SessionID,
			ParentSessionID: tctx.Identity.ParentSessionID,
			ProjectID:       tctx.Identity.ProjectID,
		},
	})
	if err != nil {
		return "", recallReject(err)
	}

	if !toolreach.FromContext(ctx).Known() && (len(tctx.Turn.TurnOfferedToolNames) > 0 || len(tctx.Turn.TurnOfferedToolSchemas) > 0) {
		ctx = toolreach.WithRequest(ctx, tools.TurnReach(tctx))
	}
	addRecallRecoveryAction(ctx, result)
	if result.History == nil && result.Record == nil {
		tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactFound, Count: len(result.Hits), Noun: "results"})
	}
	if hasSaveAs {
		if saveHandled() && result.Record != nil {
			if rawStr, ok := result.Record.Data.(string); ok && strings.TrimSpace(rawStr) != "" {
				return rawStr, nil
			}
			raw, err := literaljson.Marshal(result.Record.Data)
			if err != nil {
				return "", fmt.Errorf("encode recall saved record result: %w", err)
			}
			return string(raw), nil
		}
		return exportRecallResult(ctx, tctx, saveAs, result, intArgOrZero(args, "limit"))
	}
	for _, hit := range result.Hits {
		tctx.RecordSourceContext(hit.SourceContext)
	}
	raw, err := literaljson.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("encode recall result: %w", err)
	}
	return string(raw), nil
}

func isRecordOnlyRecallTurn(tctx tools.ToolContext) bool {
	if len(tctx.Turn.TurnOfferedToolSchemas) == 0 {
		return false
	}
	schema, ok := tctx.Turn.TurnOfferedToolSchemas[recall.ToolName]
	if !ok || schema == nil {
		return false
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return false
	}
	_, hasRecord := props["record"]
	_, hasQuery := props["query"]
	_, hasHistory := props["history"]
	return hasRecord && !hasQuery && !hasHistory
}

func parseWindowArgs(args map[string]any) (*recall.WindowRequest, error) {
	rawWindow, exists := args["window"]
	if !exists {
		return nil, nil
	}
	fields, ok := rawWindow.(map[string]any)
	if !ok || fields == nil {
		return nil, &recall.ErrWindowInvalid{Field: "window", Reason: "window must be a JSON object"}
	}
	w := &recall.WindowRequest{}
	for key, val := range fields {
		switch key {
		case "start_line":
			n, ok := strictIntArg(val)
			if !ok {
				return nil, &recall.ErrWindowInvalid{Field: "window.start_line", Reason: "start_line must be an integer"}
			}
			w.StartLine = &n
		case "end_line":
			n, ok := strictIntArg(val)
			if !ok {
				return nil, &recall.ErrWindowInvalid{Field: "window.end_line", Reason: "end_line must be an integer"}
			}
			w.EndLine = &n
		case "context":
			n, ok := strictIntArg(val)
			if !ok {
				return nil, &recall.ErrWindowInvalid{Field: "window.context", Reason: "context must be an integer"}
			}
			w.Context = n
		case "start_rune":
			n, ok := strictIntArg(val)
			if !ok {
				return nil, &recall.ErrWindowInvalid{Field: "window.start_rune", Reason: "start_rune must be an integer"}
			}
			w.StartRune = n
		case "body_digest":
			s, ok := val.(string)
			if !ok {
				return nil, &recall.ErrWindowInvalid{Field: "window.body_digest", Reason: "body_digest must be a string"}
			}
			w.BodyDigest = s
		case "terms":
			rawTerms, ok := val.([]any)
			if !ok {
				if strTerms, okStr := val.([]string); okStr {
					w.Terms = strTerms
					continue
				}
				return nil, &recall.ErrWindowInvalid{Field: "window.terms", Reason: "terms must be an array of strings"}
			}
			terms := make([]string, 0, len(rawTerms))
			for _, item := range rawTerms {
				s, ok := item.(string)
				if !ok {
					return nil, &recall.ErrWindowInvalid{Field: "window.terms", Reason: "each term must be a string"}
				}
				terms = append(terms, s)
			}
			w.Terms = terms
		default:
			return nil, &recall.ErrWindowInvalid{Field: "window." + key, Reason: fmt.Sprintf("unknown window field %q", key)}
		}
	}
	return w, nil
}

const maxSafeFloatInt = (1 << 53) - 1

func strictInt64Arg(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if n >= -maxSafeFloatInt && n <= maxSafeFloatInt && float64(int64(n)) == n {
			return int64(n), true
		}
	}
	return 0, false
}

func strictIntArg(v any) (int, bool) {
	n, ok := strictInt64Arg(v)
	if !ok || n < math.MinInt || n > math.MaxInt {
		return 0, false
	}
	return int(n), true
}

// recallReject preserves structured recovery failures, including original
// domain-reader ToolReject errors returned through bound record views.
func recallReject(err error) error {
	var existing *toolrejection.ToolReject
	if errors.As(err, &existing) {
		return existing
	}
	var recordInvalid *recall.ErrRecordInvalid
	if errors.As(err, &recordInvalid) {
		data := map[string]any{"field": recordInvalid.Field, "reason": recordInvalid.Reason}
		if recordInvalid.View != "" {
			data["view"] = recordInvalid.View
		}
		return &toolrejection.ToolReject{Code: recallRecordInvalid, Retryable: true, Data: data}
	}
	var recordDenied *recall.ErrRecordDenied
	if errors.As(err, &recordDenied) {
		return &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: false,
			Data:      map[string]any{"view": recordDenied.View, "reason": recordDenied.Reason},
		}
	}
	var recordUnavailable *recall.ErrRecordUnavailable
	if errors.As(err, &recordUnavailable) {
		return &toolrejection.ToolReject{
			Code:      recallUnavailable,
			Retryable: false,
			Data:      map[string]any{"view": recordUnavailable.View, "reason": recordUnavailable.Reason},
		}
	}
	var windowInvalid *recall.ErrWindowInvalid
	if errors.As(err, &windowInvalid) {
		return &toolrejection.ToolReject{
			Code:      recallWindowInvalid,
			Retryable: true,
			Data:      map[string]any{"field": windowInvalid.Field, "reason": windowInvalid.Reason},
		}
	}
	var coordinates *recall.ErrHistoryCoordinates
	if errors.As(err, &coordinates) {
		return &toolrejection.ToolReject{Code: recallHistoryInvalid, Retryable: true, Data: recallCoordinateRejectFacts(coordinates)}
	}
	var denied *recall.ErrScopeDenied
	if asScopeDenied(err, &denied) {
		return &toolrejection.ToolReject{
			Code:      recallScopeNotPermitted,
			Retryable: true,
			Data:      map[string]any{"role": string(denied.Role), "widen": string(denied.Widen)},
		}
	}
	var liveCode *recall.ErrLiveCodeRequested
	if asLiveCode(err, &liveCode) {
		return &toolrejection.ToolReject{
			Code:      recallLiveCodeNotInScope,
			Retryable: true,
			Data:      map[string]any{"kind": liveCode.Kind},
		}
	}
	var parseErr *search.ParseError
	if asParseError(err, &parseErr) {
		return &toolrejection.ToolReject{
			Code:      recallQueryInvalid,
			Retryable: true,
			Data: map[string]any{
				"field": parseErr.Field, "recall_allowed_fields": search.DSLFieldAllowlist(),
				"offset": parseErr.Offset, "reason": parseErr.Message,
				"recall_query_time_invalid": parseErr.Field == "after" || parseErr.Field == "before",
			},
		}
	}
	return &toolrejection.ToolReject{
		Code:      recallUnavailable,
		Retryable: false,
		Data:      map[string]any{"reason": err.Error()},
	}
}

func asScopeDenied(err error, target **recall.ErrScopeDenied) bool {
	var v *recall.ErrScopeDenied
	ok := errors.As(err, &v)
	if ok {
		*target = v
	}
	return ok
}

func asLiveCode(err error, target **recall.ErrLiveCodeRequested) bool {
	var v *recall.ErrLiveCodeRequested
	ok := errors.As(err, &v)
	if ok {
		*target = v
	}
	return ok
}

func asParseError(err error, target **search.ParseError) bool {
	var v *search.ParseError
	ok := errors.As(err, &v)
	if ok {
		*target = v
	}
	return ok
}

func stringArgOrEmpty(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

func intArgOrZero(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func RegisterRecallTool(reg *tools.DefaultRegistry, svc *recall.Service) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if svc == nil {
		return fmt.Errorf("recall service required")
	}
	return reg.Register(recall.ToolName, func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		return runRecall(ctx, args, tctx, svc)
	})
}
