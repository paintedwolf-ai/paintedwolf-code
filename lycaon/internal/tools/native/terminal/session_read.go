package terminal

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"math"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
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
	ID                     string `json:"id"`
	Text                   string `json:"text"`
	BytesReturned          int    `json:"bytes_returned"`
	Truncated              bool   `json:"truncated"`
	PageContinuation       bool   `json:"page_continuation"`
	EvictedBytes           int64  `json:"evicted_bytes"`
	Running                bool   `json:"running"`
	ExitCode               *int   `json:"exit_code,omitempty"`
	StartCursor            int64  `json:"start_cursor"`
	NextCursor             int64  `json:"next_cursor"`
	AvailableThroughCursor int64  `json:"available_through_cursor"`
	TruncationBanner       string `json:"truncation_banner,omitempty"`
	confine.Report
	Receipt                surveyreceipt.Receipt       `json:"receipt"`
	ChildReceipts          []bgprocess.PTYChildReceipt `json:"child_receipts,omitempty"`
	ChildReceiptsTotal     int                         `json:"child_receipts_total,omitempty"`
	ChildReceiptsTruncated bool                        `json:"child_receipts_truncated,omitempty"`
}

// ReadHandler builds the terminal_read handler.
func ReadHandler(bg *bgprocess.Registry) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseTerminalReadArgs(args)
		if err != nil {
			return "", err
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
		out, _ := literaljson.Marshal(payload)
		return string(out), nil
	}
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
		ExitCode:               res.ExitCode,
		StartCursor:            res.StartCursor,
		NextCursor:             res.NextCursor,
		AvailableThroughCursor: res.AvailableThroughCursor,
		TruncationBanner:       banner,
	}
	out.Receipt = terminalReceipt(ReadToolName, tctx, id, res.StartCursor, res.BytesReturned)
	out.Receipt.Truncated = out.Truncated
	out.ChildReceipts, out.ChildReceiptsTotal, out.ChildReceiptsTruncated = bg.Terminal.DrainPTYChildReceipts(tctx.Identity.SessionID, id)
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
		return terminalReadArgs{}, toolrejection.RejectInvalidArguments("TERMINAL_ID_REQUIRED", map[string]any{"reason": "missing_id"})
	}
	out := terminalReadArgs{ID: id}
	if v, ok := intArg(args["idle_ms"]); ok && v > 0 {
		out.IdleMS = v
	}
	if v, ok := intArg(args["timeout_ms"]); ok && v > 0 {
		out.TimeoutMS = v
	}
	if v, ok := intArg(args["max_bytes"]); ok {
		out.MaxBytes = v
		if out.MaxBytes < 1024 || out.MaxBytes > maxTerminalReadBytes {
			return terminalReadArgs{}, toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "max_bytes_out_of_range"})
		}
	}
	return out, nil
}

func intArg(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}
