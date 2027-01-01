package terminal

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type terminalCloseArgs struct {
	ID string `json:"id"`
}

type terminalCloseResult struct {
	ID       string          `json:"id"`
	Running  bool            `json:"running,omitempty"`
	Liveness api.JobLiveness `json:"liveness,omitempty"`
	ExitCode *int            `json:"exit_code,omitempty"`
	// ExecFailure names what the stop left running.
	ExecFailure *hostcmd.ExecFailure `json:"exec_failure,omitempty"`
	Closed      bool                 `json:"closed"`
	confine.Report
}

// CloseHandler builds the terminal_close handler.
func CloseHandler(bg *bgprocess.Registry) tools.ToolHandler {
	return func(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseTerminalCloseArgs(args)
		if err != nil {
			return "", err
		}
		if err := bg.Terminal.LookupPTY(tctx.Identity.SessionID, in.ID); err != nil {
			return "", terminalHandleReject(bg, tctx.Identity.SessionID, in.ID, err)
		}
		subject, _ := bg.CommandLine(tctx.Identity.SessionID, in.ID)
		tctx.SetDisplaySubject(subject)
		res, err := bg.Terminal.ClosePTY(tctx.Identity.SessionID, in.ID)
		if err != nil {
			return "", mapTerminalLifecycleReject(err, in.ID)
		}
		stateClosed(tctx.Effects.Out)
		out, _ := literaljson.Marshal(terminalClosePayload(tctx, in.ID, res))
		return string(out), nil
	}
}

func terminalClosePayload(tctx tools.ToolContext, id string, res bgprocess.PTYCloseResult) terminalCloseResult {
	return terminalCloseResult{
		ID:          id,
		Running:     res.Running,
		Liveness:    res.Liveness,
		ExitCode:    res.ExitCode,
		ExecFailure: res.Failure,
		Closed:      true,
		Report:      stampBoundary(tctx, CloseToolName, closeObservation(res)),
	}
}

func parseTerminalCloseArgs(args map[string]any) (terminalCloseArgs, error) {
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return terminalCloseArgs{}, toolrejection.RejectInvalidArguments(policycode.TerminalIdRequired, map[string]any{"reason": "missing_id"})
	}
	return terminalCloseArgs{ID: id}, nil
}
