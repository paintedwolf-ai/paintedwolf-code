package terminal

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type terminalSendArgs struct {
	ID      string
	Input   string
	Observe TerminalObserveMode
}

// SendResult omits byte counts because resolved input lengths can disclose protected material.
type SendResult struct {
	ID       string                  `json:"id"`
	Running  bool                    `json:"running"`
	Observe  TerminalObserveMode     `json:"observe"`
	Surface  string                  `json:"surface,omitempty"`
	State    *terminalSnapshotState  `json:"state,omitempty"`
	Snapshot *terminalSnapshotGrid   `json:"snapshot,omitempty"`
	Coverage *terminalScreenCoverage `json:"coverage,omitempty"`
	Delta    *TerminalReadResult     `json:"delta,omitempty"`
	Caption  string                  `json:"caption,omitempty"`
	Mime     string                  `json:"mime,omitempty"`
	Width    int                     `json:"width,omitempty"`
	Height   int                     `json:"height,omitempty"`
	confine.Report
	toolcontract.LaunchDrafts
	Receipt *surveyreceipt.Receipt `json:"receipt,omitempty"`
}

// SendHandler builds the terminal_send handler.
func SendHandler(bg *bgprocess.Registry) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseTerminalSendArgs(args)
		if err != nil {
			return "", err
		}
		if err := requireTerminalRunning(bg, tctx.Identity.SessionID, in.ID); err != nil {
			return "", err
		}
		subject, _ := bg.CommandLine(tctx.Identity.SessionID, in.ID)
		tctx.SetDisplaySubject(subject)
		input, err := tctx.Effects.Secrets.RenderTerminalInput(in.Input)
		if err != nil {
			return "", &toolrejection.ToolReject{
				Code: policycode.TerminalControlUnknown,
				Data: map[string]any{"reason": err.Error()},
			}
		}
		if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
			return "", toolrejection.HeldHandOffReject("terminal_send", err)
		}
		drafts, err := tools.SaveLaunchDrafts(ctx, tctx)
		if err != nil {
			return "", err
		}
		ack, err := input.Prepare(ctx)
		if err != nil {
			return "", toolrejection.HeldHandOffReject("terminal_send", err)
		}
		if typed := tctx.Invocation.Typed; typed != nil {
			// Read again at the write: the program may have ended during a review.
			if typed.RunsChanged && bg.Terminal.MayReachShell(tctx.Identity.SessionID, in.ID) {
				return "", &toolrejection.ToolReject{Code: policycode.TerminalLineUnknown}
			}
			if tctx.Effects.Out != nil {
				tctx.Effects.Out.Facts.Typed = typed
			}
			// Held before the write: a write that fails may still have typed a part.
			if err := bg.Terminal.HoldTyping(tctx.Identity.SessionID, in.ID, typed.Next); err != nil {
				return "", mapTerminalLifecycleReject(err, in.ID)
			}
		}
		n, err := bg.Terminal.WritePTYCount(tctx.Identity.SessionID, in.ID, input.Bytes())
		ack(n)
		if err != nil {
			return "", mapTerminalLifecycleReject(err, in.ID)
		}
		running := bg.RequireRunning(tctx.Identity.SessionID, in.ID) == nil
		outPayload := SendResult{ID: in.ID, Running: running, Observe: in.Observe, LaunchDrafts: drafts}
		if report, reportErr := bg.Terminal.PTYReport(tctx.Identity.SessionID, in.ID); reportErr == nil {
			outPayload.Report = report
		}
		switch in.Observe {
		case terminalObserveAck:
		case terminalObserveDelta:
			delta, err := readTerminal(ctx, bg, tctx, SendToolName, in.ID, 0, 0, defaultTerminalReadBytes, true)
			if err != nil {
				return "", err
			}
			outPayload.Delta = &delta
			outPayload.Report = delta.Report
			outPayload.Running = delta.Running
		case terminalObserveScreen:
			snap, err := captureTerminalSnapshot(ctx, bg, tctx, SendToolName, in.ID, 0, 0, "", false)
			if err != nil {
				return "", err
			}
			attachSnapshotToSend(&outPayload, snap)
		}
		stateProcess(tctx.Effects.Out, outPayload.Running)
		out, _ := literaljson.Marshal(outPayload)
		return string(out), nil
	}
}

func attachSnapshotToSend(out *SendResult, snap SnapshotResult) {
	state := snap.State
	grid := snap.Snapshot
	out.Surface = snap.Surface
	out.State = &state
	out.Snapshot = &grid
	coverage := snap.Coverage
	out.Coverage = &coverage
	out.Caption = snap.Caption
	out.Mime = snap.Mime
	out.Width = snap.Width
	out.Height = snap.Height
	receipt := snap.Receipt
	out.Receipt = &receipt
	if snap.Report != nil {
		out.Report = *snap.Report
	}
	out.Running = snap.State.Running
}

func parseTerminalSendArgs(args map[string]any) (terminalSendArgs, error) {
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return terminalSendArgs{}, toolrejection.RejectInvalidArguments(policycode.TerminalIdRequired, map[string]any{"reason": "missing_id"})
	}
	input, _ := args["input"].(string)
	if input == "" {
		return terminalSendArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "missing_input"})
	}
	observe, err := parseTerminalObserve(args)
	if err != nil {
		return terminalSendArgs{}, err
	}
	out := terminalSendArgs{ID: id, Input: input, Observe: observe}
	return out, nil
}
