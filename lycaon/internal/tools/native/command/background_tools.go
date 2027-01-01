package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CommandOutputTool returns buffered stdout/stderr for a background process handle.
type CommandOutputTool struct {
	Registry *bgprocess.Registry
}

func (t *CommandOutputTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if t.Registry == nil {
		return "", fmt.Errorf("background registry not configured")
	}
	handle, _ := args["handle"].(string)
	if handle == "" {
		return "", &toolrejection.ToolReject{Code: policycode.BackgroundHandleRequired, Data: map[string]any{}}
	}
	subject, _ := t.Registry.CommandLine(tctx.Identity.SessionID, handle)
	tctx.SetDisplaySubject(subject)
	cursor, err := parseCommandOutputCursor(args["cursor"])
	if err != nil {
		return "", err
	}
	snapshot, err := t.Registry.Output.ReadCommandOutput(ctx, tctx.Identity.SessionID, handle, cursor)
	if err != nil {
		if errors.Is(err, bgprocess.ErrProcessNotFound) {
			return "", missingCommandHandleReject(t.Registry, tctx.Identity.SessionID, handle)
		}
		if reject := rejectOutputScreenLimit(captureprojection.ScreeningLimit(err), snapshot.Output.ExitCode, nil); reject != nil {
			return "", reject
		}
		return "", err
	}
	out := commandOutputOf(snapshot.Output, snapshot.TerminationReason)
	capBackgroundOutput(&out, 0)
	payload := observeBackgroundOutput(tctx, out, snapshot.Confinement, snapshot.TerminationReason, snapshot.SettledProcesses)
	payload.ExecFailure = snapshot.Failure
	payload.ProgramStopCode = snapshot.ProgramStopCode
	payload.NotStarted, payload.NotStartedCount = snapshot.Unstarted.First, snapshot.Unstarted.Count
	if programs := snapshot.Confinement.Programs(); programs != nil {
		t.Registry.Output.NoteFailuresTold(tctx.Identity.SessionID, handle, programs.Failed.Count())
	}
	encoded, err := literaljson.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("command_output encode: %w", err)
	}
	if snapshot.Output.ExitCode != nil {
		tctx.Effects.Out.AddLastingEnd(owedresults.KindProcess.End(handle))
	}
	return string(encoded), nil
}

func parseCommandOutputCursor(raw any) (int64, error) {
	if raw == nil {
		return 0, nil
	}
	if number, ok := raw.(json.Number); ok {
		raw = number.String()
	}
	switch v := raw.(type) {
	case string:
		if !isCanonicalDecimalOffset(v) {
			return 0, invalidCommandOutputCursor()
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0, invalidCommandOutputCursor()
		}
		return n, nil
	case int:
		if v < 0 {
			return 0, invalidCommandOutputCursor()
		}
		return int64(v), nil
	case int64:
		if v < 0 {
			return 0, invalidCommandOutputCursor()
		}
		return v, nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, invalidCommandOutputCursor()
		}
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Trunc(v) != v || v >= 9223372036854775808.0 {
			return 0, invalidCommandOutputCursor()
		}
		return int64(v), nil
	default:
		return 0, invalidCommandOutputCursor()
	}
}

func isCanonicalDecimalOffset(s string) bool {
	if s == "" {
		return false
	}
	if s == "0" {
		return true
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func invalidCommandOutputCursor() error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
		"tool":                 "command_output",
		"argument_schema_tool": "command_output",
		"field":                "cursor",
		"reason":               "invalid_cursor",
	})
}

// commandOutput is command_output's view of retained output, in the tool's
// handle and cursor vocabulary.
type commandOutput struct {
	Handle            string                      `json:"handle"`
	Cursor            string                      `json:"cursor"`
	NextCursor        string                      `json:"next_cursor"`
	Chunks            []bgprocess.OutputChunk     `json:"chunks"`
	Running           bool                        `json:"running"`
	AwaitingApproval  bool                        `json:"awaiting_approval,omitempty"`
	Truncated         bool                        `json:"truncated,omitempty"`
	ExitCode          *int                        `json:"exit_code,omitempty"`
	TerminationReason bgprocess.TerminationReason `json:"termination_reason,omitempty"`
}

func commandOutputOf(raw bgprocess.RawOutput, reason bgprocess.TerminationReason) commandOutput {
	return commandOutput{
		Handle:            raw.Handle,
		Cursor:            strconv.FormatInt(raw.From, 10),
		NextCursor:        strconv.FormatInt(raw.Next, 10),
		Chunks:            raw.Chunks,
		Running:           raw.Running,
		AwaitingApproval:  raw.AwaitingPerson,
		Truncated:         raw.Truncated,
		ExitCode:          raw.ExitCode,
		TerminationReason: reason,
	}
}

type commandOutputResult struct {
	commandOutput
	// ExecFailure is the run error the exit status does not carry.
	ExecFailure      *hostcmd.ExecFailure `json:"exec_failure,omitempty"`
	ProgramStopCode  string               `json:"program_stop_code,omitempty"`
	NotStarted       string               `json:"not_started,omitempty"`
	NotStartedCount  int                  `json:"not_started_count,omitempty"`
	SettledProcesses int                  `json:"settled_processes,omitempty"`
	Network          []confine.EgressHost `json:"network,omitempty"`
	confine.Report
}

func observeBackgroundOutput(
	tctx tools.ToolContext,
	out commandOutput,
	confinement bgprocess.JobConfinement,
	terminationReason bgprocess.TerminationReason,
	settledProcesses osprocess.Ended,
) commandOutputResult {
	report := confinement.Report
	network := confinement.Network()
	refusals := confinement.Refusals()
	observed := confinement.RefusalContext(out.Running, terminationReason, settledProcesses)
	if out.Running {
		observed.RunningHandle = out.Handle
	}
	stamped := confine.StampRefusal("command_output", tctx.Identity.SessionID, confinement.Boundary, observed)
	merged := confinement.MergedObservation(stamped.Observation)
	stamped.Observation = confine.Observation{Settled: merged.Settled, OutputLeftOpen: merged.OutputLeftOpen}
	if confinement.Boundary.Applied {
		stamped.Observation = merged
		report.BoundaryRefusal = string(stamped.Attribution)
	}
	if out.Running {
		stamped.Observation.Settled, stamped.Observation.OutputLeftOpen = confine.Settled{}, false
	}
	settledProcesses = stamped.Observation.Settled.Ended
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.Facts = tools.ApplyRefusalFacts(tctx.Effects.Out.Facts, stamped)
	}
	return commandOutputResult{commandOutput: out, SettledProcesses: settledProcesses.Count, Network: network, Report: report.WithSandboxRefusals(refusals)}
}

// missingCommandHandleReject names the command jobs running in the session, or
// says that there are none.
func missingCommandHandleReject(reg *bgprocess.Registry, sessionID, handle string) error {
	var running []string
	for _, job := range reg.ActiveJobs(sessionID) {
		running = append(running, job.Handle)
	}
	reject := &toolrejection.ToolReject{Code: policycode.BackgroundHandleNotFound, Data: map[string]any{"handle": handle}}
	if len(running) == 0 {
		reject.Code = policycode.CommandOutputNoLiveJob
	}
	reject.SetOpenHandles(running)
	return reject
}

func commandStartError(err error) error {
	if err == nil {
		return nil
	}
	if tr := rejectStartCommandNotFound(err); tr != nil {
		return tr
	}
	if tr := rejectStartCommandExecDenied(err); tr != nil {
		return tr
	}
	var backgroundCapacity *bgprocess.BackgroundCapacityError
	if errors.As(err, &backgroundCapacity) {
		return &toolrejection.ToolReject{
			Code: policycode.BackgroundCapReached,
			Data: map[string]any{"background_limit": backgroundCapacity.Limit, "live_terminal_ids": backgroundCapacity.TerminalIDs, "live_command_handles": backgroundCapacity.CommandHandles},
		}
	}
	var capacity *bgprocess.AwaitedCapacityError
	if errors.As(err, &capacity) {
		return &toolrejection.ToolReject{Code: policycode.CommandConcurrencyCapReached, Data: map[string]any{
			"max_awaited": capacity.Limit, "count": len(capacity.Handles),
			"live_command_handles": capacity.Handles,
		}}
	}
	var conflict *bgprocess.StartConflict
	if !errors.As(err, &conflict) {
		return err
	}
	code := policycode.CommandInFlight
	if errors.Is(conflict, bgprocess.ErrDuplicateRunning) {
		code = policycode.CommandDuplicateRunning
	}
	return &toolrejection.ToolReject{Code: code, Data: map[string]any{
		"live_command_handles": conflict.Handles, "handles_text": strings.Join(conflict.Handles, ", "),
	}}
}

// capBackgroundOutput caps aggregate command_output chunk text at the spill-file ceiling.
func capBackgroundOutput(out *commandOutput, maxBytes int) {
	if out == nil || len(out.Chunks) == 0 {
		return
	}
	var b strings.Builder
	for _, c := range out.Chunks {
		b.WriteString(c.Text)
	}
	joined := b.String()
	capped, truncated, _ := capOpaqueTail(joined, maxBytes)
	if !truncated {
		return
	}
	out.Truncated = true
	out.Chunks = []bgprocess.OutputChunk{
		{Cursor: out.Chunks[0].Cursor, Stream: out.Chunks[0].Stream, Text: capped},
	}
}
