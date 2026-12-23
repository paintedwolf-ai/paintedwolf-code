package terminal

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type terminalReadArgs struct {
	ID        string `json:"id"`
	IdleMS    int    `json:"idle_ms"`
	TimeoutMS int    `json:"timeout_ms"`
	MaxBytes  int    `json:"max_bytes"`
}

// TerminalReadResult is one lossless stateful terminal_read page.
type TerminalReadResult struct {
	ID                     string          `json:"id"`
	Text                   string          `json:"text"`
	BytesReturned          int             `json:"bytes_returned"`
	Truncated              bool            `json:"truncated"`
	PageContinuation       bool            `json:"page_continuation"`
	EvictedBytes           int64           `json:"evicted_bytes"`
	Running                bool            `json:"running"`
	Liveness               api.JobLiveness `json:"liveness,omitempty"`
	ExitCode               *int            `json:"exit_code,omitempty"`
	StartCursor            int64           `json:"start_cursor"`
	NextCursor             int64           `json:"next_cursor"`
	AvailableThroughCursor int64           `json:"available_through_cursor"`
	TruncationBanner       string          `json:"truncation_banner,omitempty"`
	confine.Report
	Receipt surveyreceipt.Receipt `json:"receipt"`
}

// ReadHandler builds the terminal_read handler.
func ReadHandler(bg *bgprocess.Registry) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseTerminalReadArgs(args)
		if err != nil {
			return "", err
		}
		saveAs, hasSaveAs, err := tools.SaveAsArg(args)
		if err != nil {
			return "", err
		}
		if hasSaveAs {
			effect, replayed, preErr := tools.PreflightSaveAs(ctx, tctx, ReadToolName, saveAs)
			if preErr != nil {
				return "", preErr
			}
			if replayed != nil {
				return tools.FormatReplayedSaveAs(replayed)
			}
			saveAs = effect.RelPath
		}
		if err := bg.Terminal.LookupPTY(tctx.Identity.SessionID, in.ID); err != nil {
			return "", mapTerminalLifecycleReject(err, in.ID)
		}
		subject, _ := bg.CommandLine(tctx.Identity.SessionID, in.ID)
		tctx.SetDisplaySubject(subject)
		payload, err := readTerminal(ctx, bg, tctx, ReadToolName, in.ID, in.IdleMS, in.TimeoutMS, in.MaxBytes, false)
		if err != nil {
			return "", err
		}
		stateProcess(tctx.Effects.Out, payload.Running)
		out, _ := literaljson.Marshal(payload)
		if hasSaveAs {
			origin := scratchexport.OriginInput{Custody: scratchexport.CustodyMixed, ExternalUntrusted: true, SourceTool: ReadToolName}
			meta := terminalReadSaveAsMetadata(in.ID, payload)
			facts := tools.SingleJSONExportFacts{
				ProducerTruncated: payload.Truncated || payload.EvictedBytes > 0,
			}
			if avail := payload.AvailableThroughCursor - payload.StartCursor; avail >= 0 {
				facts.OriginalTotal = &avail
			}
			if payload.Running || payload.PageContinuation {
				facts.Continuation = map[string]any{
					"next_cursor":              payload.NextCursor,
					"available_through_cursor": payload.AvailableThroughCursor,
					"running":                  payload.Running,
				}
			}
			return tools.PublishSingleJSONResponse(ctx, tctx, saveAs, string(out), origin, meta, facts)
		}
		return string(out), nil
	}
}

func terminalReadSaveAsMetadata(id string, payload TerminalReadResult) map[string]any {
	meta := map[string]any{
		"id":                       id,
		"running":                  payload.Running,
		"bytes_returned":           payload.BytesReturned,
		"truncated":                payload.Truncated,
		"page_continuation":        payload.PageContinuation,
		"evicted_bytes":            payload.EvictedBytes,
		"start_cursor":             payload.StartCursor,
		"next_cursor":              payload.NextCursor,
		"available_through_cursor": payload.AvailableThroughCursor,
	}
	if payload.ExitCode != nil {
		meta["exit_code"] = *payload.ExitCode
	}
	if payload.TruncationBanner != "" {
		meta["truncation_banner"] = payload.TruncationBanner
	}
	if payload.BoundaryRefusal != "" {
		meta["boundary_refusal"] = payload.BoundaryRefusal
	}
	if len(payload.SandboxRefusals) > 0 {
		meta["sandbox_refusals"] = payload.SandboxRefusals
	}
	return meta
}

func readTerminal(ctx context.Context, bg *bgprocess.Registry, tctx tools.ToolContext, tool, id string, idleMS, timeoutMS, maxBytes int, waitForOutput bool) (TerminalReadResult, error) {
	opts := bgprocess.PTYReadOpts{MaxBytes: maxBytes, WaitForOutput: waitForOutput}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = defaultTerminalReadBytes
	}
	if idleMS > 0 {
		opts.Idle = time.Duration(idleMS) * time.Millisecond
	}
	if timeoutMS > 0 {
		opts.Timeout = time.Duration(timeoutMS) * time.Millisecond
	}
	res, err := bg.Terminal.ReadPTY(ctx, tctx.Identity.SessionID, id, opts)
	if err != nil {
		return TerminalReadResult{}, mapTerminalLifecycleReject(err, id)
	}
	banner := terminalReadBanner(res)
	out := TerminalReadResult{
		ID:                     id,
		Text:                   res.Text,
		Report:                 stampBoundary(tctx, tool, readObservation(res)),
		BytesReturned:          res.BytesReturned,
		Truncated:              res.Truncated,
		PageContinuation:       res.PageContinuation,
		EvictedBytes:           res.EvictedBytes,
		Running:                res.Running,
		Liveness:               res.Liveness,
		ExitCode:               res.ExitCode,
		StartCursor:            res.StartCursor,
		NextCursor:             res.NextCursor,
		AvailableThroughCursor: res.AvailableThroughCursor,
		TruncationBanner:       banner,
	}
	out.Receipt = terminalReceipt(ReadToolName, tctx, id, res.StartCursor, res.BytesReturned)
	out.Receipt.Truncated = out.Truncated
	return out, nil
}

func terminalReadBanner(res bgprocess.PTYReadResult) string {
	parts := make([]string, 0, 2)
	if res.EvictedBytes > 0 {
		parts = append(parts, "TERMINAL_OUTPUT_EVICTED")
	}
	if res.PageContinuation {
		parts = append(parts, "TERMINAL_OUTPUT_CONTINUATION")
	}
	return strings.Join(parts, "\n")
}

func parseTerminalReadArgs(args map[string]any) (terminalReadArgs, error) {
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return terminalReadArgs{}, toolrejection.RejectInvalidArguments(policycode.TerminalIdRequired, map[string]any{"reason": "missing_id"})
	}
	out := terminalReadArgs{ID: id}
	if v, ok := args["idle_ms"].(float64); ok && v > 0 {
		out.IdleMS = int(v)
	}
	if v, ok := args["timeout_ms"].(float64); ok && v > 0 {
		out.TimeoutMS = int(v)
	}
	if v, ok := args["max_bytes"].(float64); ok {
		out.MaxBytes = int(v)
		if out.MaxBytes < 1024 || out.MaxBytes > maxTerminalReadBytes {
			return terminalReadArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "max_bytes_out_of_range"})
		}
	}
	return out, nil
}
