package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/api"
)

// Tool names for the terminal session family.
const (
	SendToolName     = "terminal_send"
	ReadToolName     = "terminal_read"
	OpenToolName     = "terminal_open"
	SnapshotToolName = "terminal_snapshot"
	CloseToolName    = "terminal_close"
)

const (
	defaultTerminalReadBytes = 32 << 10
	maxTerminalReadBytes     = 64 << 10
	maxTerminalColumns       = 240
	maxTerminalRows          = 120
)

func terminalReceipt(tool string, tctx tools.ToolContext, id string, cursor int64, bytesReturned int) surveyreceipt.Receipt {
	r := surveyreceipt.New(tool, id, 1, bytesReturned, false)
	sum := sha256.Sum256([]byte(strings.Join([]string{tctx.Identity.SessionID, tctx.Identity.ProjectID, id, tool, strconv.FormatInt(cursor, 10)}, "\x00")))
	r.ScopeHash = hex.EncodeToString(sum[:16])
	return r
}

func parseTerminalObserve(args map[string]any) (TerminalObserveMode, error) {
	raw, ok := args["observe"]
	if !ok {
		return terminalObserveScreen, nil
	}
	observe, ok := raw.(string)
	if !ok {
		return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "observe_must_be_string"})
	}
	mode := TerminalObserveMode(strings.TrimSpace(observe))
	if slices.Contains(AllTerminalObserveModeValues(), mode) {
		return mode, nil
	}
	return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "observe_invalid"})
}

func requireTerminalRunning(bg *bgprocess.Registry, sessionID, id string) error {
	if err := bg.RequireRunning(sessionID, id); err != nil {
		return terminalHandleReject(bg, sessionID, id, err)
	}
	if err := bg.Terminal.LookupPTY(sessionID, id); err != nil {
		return terminalHandleReject(bg, sessionID, id, err)
	}
	return nil
}

// terminalHandleReject maps a failed handle lookup and adds the terminals the
// session has open.
func terminalHandleReject(bg *bgprocess.Registry, sessionID, id string, err error) error {
	reject, mapped := toolrejection.Amend(mapTerminalLifecycleReject(err, id))
	if reject != nil {
		reject.Data = toolrejection.WithOpenHandles(reject.Data, bg.LivePTYs(sessionID))
	}
	return mapped
}

func mapTerminalLifecycleReject(err error, id string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, lycexec.ErrPTYUnsupported) {
		return &toolrejection.ToolReject{Code: policycode.TerminalUnsupported, Data: map[string]any{"reason": "pty_unsupported"}}
	}
	code, reason := policycode.TerminalNotFound, "not_found"
	switch {
	case errors.Is(err, bgprocess.ErrProcessNotRunning):
		code, reason = policycode.TerminalNotRunning, "not_running"
	case errors.Is(err, bgprocess.ErrProcessNotFound):
		// defaults
	case errors.Is(err, bgprocess.ErrBackgroundCapReached):
		code, reason = policycode.TerminalCapReached, "cap_reached"
	case errors.Is(err, bgprocess.ErrNotPTY):
		reason = "not_pty"
	default:
		return err
	}
	data := map[string]any{"reason": reason, "terminal_failure": reason, "terminal_not_pty": errors.Is(err, bgprocess.ErrNotPTY)}
	var capacity *bgprocess.BackgroundCapacityError
	if errors.As(err, &capacity) {
		data["background_limit"] = capacity.Limit
		data["live_terminal_ids"] = capacity.TerminalIDs
		data["live_command_handles"] = capacity.CommandHandles
	}
	if id != "" {
		data["id"] = id
	}
	return &toolrejection.ToolReject{Code: code, Data: data}
}

// Observing a process exit says nothing about whether its command succeeded.
func stateProcess(out *tools.ToolInvocationOut, running bool) {
	state := "finished"
	if running {
		state = "running"
	}
	out.StateCardFact(api.ActionFact{Kind: api.ActionFactProcess, State: state})
}

func stateClosed(out *tools.ToolInvocationOut) {
	out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeCompleted})
}
