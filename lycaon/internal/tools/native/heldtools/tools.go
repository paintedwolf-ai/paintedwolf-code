// Package heldtools reads and stops calls held past their foreground wait.
package heldtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// MaxAwait bounds how long held_result waits for a running call.
const MaxAwait = 30 * time.Second

// ResultTool reports a held call's state and, once settled, its result.
type ResultTool struct {
	Registry    *heldcall.Registry
	Outcomes    *invocation.OutcomeStore
	OutcomeAuth invocation.OutcomeAuthorizer
}

type resultPayload struct {
	Handle    string          `json:"handle"`
	Tool      string          `json:"tool"`
	State     string          `json:"state"`
	ElapsedMs int64           `json:"elapsed_ms"`
	Stopped   bool            `json:"stopped,omitempty"`
	Outcome   string          `json:"outcome,omitempty"`
	Codes     []string        `json:"codes,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
}

func (t *ResultTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if t.Registry == nil {
		return "", errors.New("held call registry not configured")
	}
	handle, _ := args["handle"].(string)
	handle = strings.TrimSpace(handle)
	wait := time.Duration(toolkit.ClampIntArg(args, "wait_ms", 0, 0, int(MaxAwait/time.Millisecond))) * time.Millisecond
	status, err := t.Registry.Await(ctx, tctx.Identity.SessionID, handle, wait)
	if errors.Is(err, heldcall.ErrNotFound) {
		if t.Outcomes != nil {
			return t.loadDurableHeldOutcome(ctx, handle, tctx)
		}
		return "", notFound(handle)
	}
	if err != nil {
		return "", err
	}
	// Enforce current view authority on live Registry.Await results for any
	// protected reader call (tracked independently on status.ProtectedView even
	// if PruneSessionOutcomes deleted the outcome row) OR any bound outcome row.
	if status.ProtectedView != "" {
		if t.OutcomeAuth == nil {
			return "", &toolrejection.ToolReject{Code: "RECALL_RECORD_FORBIDDEN", Data: map[string]any{"handle": handle}}
		}
		if strings.TrimSpace(status.TargetHandle) == "" {
			return "", &toolrejection.ToolReject{Code: invocation.OutcomeUnavailableCode, Data: map[string]any{"handle": handle}}
		}
		var tuple invocation.OutcomeTuple
		var lookupErr error
		if t.Outcomes != nil {
			tuple, lookupErr = t.Outcomes.LookupHeldTuple(ctx, tctx.Identity.SessionID, tctx.Identity.ProjectID, handle)
		} else {
			lookupErr = invocation.ErrOutcomeNotFound
		}
		authTuple := tuple
		if lookupErr != nil {
			authTuple = invocation.OutcomeTuple{
				SessionID:    tctx.Identity.SessionID,
				ProjectID:    tctx.Identity.ProjectID,
				ToolName:     status.Tool,
				ViewName:     status.ProtectedView,
				TargetHandle: status.TargetHandle,
			}
		}
		if authErr := t.OutcomeAuth(ctx, authTuple); authErr != nil {
			return "", &toolrejection.ToolReject{Code: "RECALL_RECORD_FORBIDDEN", Data: map[string]any{"handle": handle}}
		}
		// Fail closed if the protected binding is missing or mismatched on view/target.
		if lookupErr != nil || tuple.ViewName != status.ProtectedView || tuple.TargetHandle == "" || tuple.TargetHandle != status.TargetHandle {
			return "", &toolrejection.ToolReject{Code: invocation.OutcomeUnavailableCode, Data: map[string]any{"handle": handle}}
		}
	} else if t.Outcomes != nil {
		if tuple, lookupErr := t.Outcomes.LookupHeldTuple(ctx, tctx.Identity.SessionID, tctx.Identity.ProjectID, handle); lookupErr == nil {
			if t.OutcomeAuth == nil {
				return "", &toolrejection.ToolReject{Code: "RECALL_RECORD_FORBIDDEN", Data: map[string]any{"handle": handle}}
			}
			if authErr := t.OutcomeAuth(ctx, tuple); authErr != nil {
				return "", &toolrejection.ToolReject{Code: "RECALL_RECORD_FORBIDDEN", Data: map[string]any{"handle": handle}}
			}
		} else if !errors.Is(lookupErr, invocation.ErrOutcomeNotFound) {
			return "", &toolrejection.ToolReject{Code: invocation.OutcomeUnavailableCode, Data: map[string]any{"handle": handle}}
		}
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = handle
	}
	tctx.SetDisplaySubject(heldSubject(status))
	payload := resultPayload{
		Handle: status.Handle, Tool: status.Tool, State: "running",
		ElapsedMs: status.Elapsed.Milliseconds(), Stopped: status.Stopped,
	}
	if settled := status.Settled; settled != nil {
		payload.State = "settled"
		payload.Outcome = string(settled.Outcome)
		payload.Codes = settled.Facts.Codes
		payload.Result = encodeResult(settled.Content)
	}
	encoded, err := literaljson.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("held_result encode: %w", err)
	}
	return string(encoded), nil
}

// encodeResult embeds a JSON result as itself and any other text as a string.
func encodeResult(content string) json.RawMessage {
	if trimmed := strings.TrimSpace(content); trimmed != "" && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	encoded, err := literaljson.Marshal(content)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return encoded
}

// StopTool cancels a held call that is still running.
type StopTool struct {
	Registry *heldcall.Registry
}

func (t *StopTool) Run(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if t.Registry == nil {
		return "", errors.New("held call registry not configured")
	}
	handle, _ := args["handle"].(string)
	handle = strings.TrimSpace(handle)
	if status, err := t.Registry.Status(tctx.Identity.SessionID, handle); err == nil {
		tctx.SetDisplaySubject(heldSubject(status))
	}
	result, err := t.Registry.Stop(tctx.Identity.SessionID, handle)
	if errors.Is(err, heldcall.ErrNotFound) {
		return "", notFound(handle)
	}
	if err != nil {
		return "", err
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = handle
	}
	encoded, err := literaljson.Marshal(toolkit.ProcessStopResult{
		Handle: result.Handle, StopRequested: result.Running, Running: result.Running,
	})
	if err != nil {
		return "", fmt.Errorf("held_stop encode: %w", err)
	}
	return string(encoded), nil
}

func notFound(handle string) error {
	return &toolrejection.ToolReject{Code: "HELD_CALL_NOT_FOUND", Data: map[string]any{"handle": handle}}
}

func (t *ResultTool) loadDurableHeldOutcome(ctx context.Context, handle string, tctx tools.ToolContext) (string, error) {
	loaded, err := t.Outcomes.LoadByHeldHandle(ctx, tctx.Identity.SessionID, tctx.Identity.ProjectID, handle, t.OutcomeAuth)
	if errors.Is(err, invocation.ErrOutcomeNotFound) {
		return "", notFound(handle)
	}
	if errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		return "", &toolrejection.ToolReject{Code: "RECALL_RECORD_FORBIDDEN", Data: map[string]any{"handle": handle}}
	}
	if errors.Is(err, invocation.ErrOutcomePending) {
		payload := resultPayload{Handle: handle, Tool: "recall", State: "running"}
		encoded, encErr := literaljson.Marshal(payload)
		if encErr != nil {
			return "", fmt.Errorf("held_result encode pending: %w", encErr)
		}
		return string(encoded), nil
	}
	if err != nil {
		return "", &toolrejection.ToolReject{Code: invocation.OutcomeUnavailableCode, Data: map[string]any{"handle": handle}}
	}
	var facts guidance.ToolResultFacts
	if loaded.Record.FactsJSON != "" {
		_ = json.Unmarshal([]byte(loaded.Record.FactsJSON), &facts)
	}
	payload := resultPayload{
		Handle:  handle,
		Tool:    loaded.Record.Tuple.ToolName,
		State:   "settled",
		Outcome: string(loaded.Record.Outcome),
		Codes:   facts.Codes,
	}
	if loaded.Record.Export.Status == "succeeded" {
		expJSON, encErr := literaljson.Marshal(map[string]any{
			"export_status":   loaded.Record.Export.Status,
			"export_rel_path": loaded.Record.Export.RelPath,
			"export_sha256":   loaded.Record.Export.SHA256,
			"export_bytes":    loaded.Record.Export.Bytes,
		})
		if encErr != nil {
			return "", fmt.Errorf("held_result encode export: %w", encErr)
		}
		payload.Result = expJSON
	} else {
		payload.Result = encodeResult(string(loaded.Body))
	}
	encoded, encErr := literaljson.Marshal(payload)
	if encErr != nil {
		return "", fmt.Errorf("held_result encode durable: %w", encErr)
	}
	return string(encoded), nil
}

// Register adds the held-call control tool to a registry.
// Held call results are read via recall record view "held.call".
func Register(reg *tools.DefaultRegistry, held *heldcall.Registry) error {
	if err := reg.Register("held_result", (&ResultTool{Registry: held}).Run); err != nil {
		return err
	}
	return reg.Register("held_stop", (&StopTool{Registry: held}).Run)
}

// RegisterWithOutcomes adds the held-call control tool to a registry;
// held.call reads are bound directly onto recall via ResultTool with outcomes.
func RegisterWithOutcomes(reg *tools.DefaultRegistry, held *heldcall.Registry, _ *invocation.OutcomeStore, _ invocation.OutcomeAuthorizer) error {
	return Register(reg, held)
}

func heldSubject(status heldcall.Status) string {
	if status.DisplayTitle != "" {
		return status.DisplayTitle
	}
	return strings.ReplaceAll(status.Tool, "_", " ")
}
