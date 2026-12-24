package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const commandOutputToolName = "command_output"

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
	saveAs := tctx.Execution.SaveAs
	snapshot, err := t.Registry.Output.ReadCommandOutput(ctx, tctx.Identity.SessionID, handle, cursor)
	if err != nil {
		if errors.Is(err, bgprocess.ErrProcessNotFound) {
			return "", missingCommandHandleReject(t.Registry, tctx.Identity.SessionID, handle)
		}
		if reject := rejectOutputScreenLimit(captureprojection.ScreeningLimit(err), snapshot.Output.ExitCode, nil); reject != nil {
			if snapshot.Output.ExitCode != nil {
				t.Registry.Observe(tctx.Identity.SessionID, handle)
			}
			return "", reject
		}
		return "", err
	}
	out := commandOutputOf(snapshot.Output, snapshot.TerminationReason)
	capBackgroundOutput(&out, 0)
	payload := observeBackgroundOutput(tctx, out, snapshot.Confinement, snapshot.TerminationReason, snapshot.SettledProcesses)
	payload.ExecFailure = snapshot.Failure
	payload.ProgramStopCode = snapshot.ProgramStopCode
	payload.ProgramResult = snapshot.ProgramResult
	if strings.TrimSpace(snapshot.SaveAsResponse) != "" && json.Valid([]byte(snapshot.SaveAsResponse)) {
		payload.SaveAsResult = json.RawMessage(snapshot.SaveAsResponse)
	}
	encoded, err := literaljson.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("command_output encode: %w", err)
	}
	if saveAs != "" {
		origin := scratchexport.OriginInput{Custody: scratchexport.CustodyMixed, ExternalUntrusted: true, SourceTool: commandOutputToolName}
		meta := commandOutputSaveAsMetadata(handle, cursor, payload)
		facts := tools.SingleJSONExportFacts{
			ProducerTruncated: payload.Truncated,
		}
		if payload.Running || payload.Truncated {
			facts.Continuation = map[string]any{"cursor": payload.NextCursor, "running": payload.Running}
		}
		resp, pubErr := tools.PublishSingleJSONResponse(ctx, tctx, saveAs, string(encoded), origin, meta, facts)
		if pubErr != nil {
			return "", pubErr
		}
		// Refusals are preserved inline in both the saved envelope metadata and
		// any fallback payload, so acknowledge them only after delivery succeeds.
		t.Registry.Output.NoteRefusalsShown(tctx.Identity.SessionID, handle, len(payload.SandboxRefusals))
		snapshot.ExitObservation.Observe()
		return resp, nil
	}
	if len(payload.Chunks) > 0 || !payload.Running {
		// The job drops its oldest output, so a later read may not return this again.
		kept, _ := literaljson.MarshalIndent(payload, "", "  ")
		tctx.KeepResult(string(kept), append([]string{"command:" + handle}, snapshot.Sources...)...)
	}
	t.Registry.Output.NoteRefusalsShown(tctx.Identity.SessionID, handle, len(payload.SandboxRefusals))
	snapshot.ExitObservation.Observe()
	return string(encoded), nil
}

func commandOutputSaveAsMetadata(handle string, cursor int64, payload commandOutputResult) map[string]any {
	meta := map[string]any{
		"handle":      handle,
		"cursor":      strconv.FormatInt(cursor, 10),
		"next_cursor": payload.NextCursor,
		"running":     payload.Running,
	}
	if payload.AwaitingApproval {
		meta["awaiting_approval"] = true
	}
	if payload.Truncated {
		meta["truncated"] = true
	}
	if payload.ExitCode != nil {
		meta["exit_code"] = *payload.ExitCode
	}
	if payload.TerminationReason != "" {
		meta["termination_reason"] = payload.TerminationReason
	}
	if payload.ExecFailure != nil {
		meta["exec_failure"] = payload.ExecFailure
	}
	if payload.ProgramStopCode != "" {
		meta["program_stop_code"] = payload.ProgramStopCode
	}
	if len(payload.SaveAsResult) > 0 {
		meta["save_as_result"] = payload.SaveAsResult
	}
	if payload.SettledProcesses > 0 {
		meta["settled_processes"] = payload.SettledProcesses
	}
	if len(payload.Network) > 0 {
		meta["network"] = payload.Network
	}
	if payload.BoundaryRefusal != "" {
		meta["boundary_refusal"] = payload.BoundaryRefusal
	}
	if len(payload.SandboxRefusals) > 0 {
		meta["sandbox_refusals"] = payload.SandboxRefusals
	}
	return meta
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
	SaveAsResult     json.RawMessage      `json:"save_as_result,omitempty"`
	// ProgramResult is the settled result of the job's program: its verdict,
	// failed steps, changed files and output files.
	ProgramResult    json.RawMessage      `json:"program_result,omitempty"`
	SettledProcesses int                  `json:"settled_processes,omitempty"`
	Network          []confine.EgressHost `json:"network,omitempty"`
	confine.Report
}

func observeBackgroundOutput(
	tctx tools.ToolContext,
	out commandOutput,
	confinement bgprocess.JobConfinement,
	terminationReason bgprocess.TerminationReason,
	settledProcesses int,
) commandOutputResult {
	report := confinement.Report
	network := confinement.Network()
	refusals := confinement.Refusals()
	if out.Running {
		settledProcesses = 0
	}
	if confinement.Boundary.Applied {
		stamped := confine.StampRefusal(
			"command_output", tctx.Identity.SessionID, confinement.Boundary,
			confine.RefusalContext{
				MediatedNetwork:        network,
				RemotePackageExecution: report.RemotePackageExecution,
				Running:                out.Running,
				TerminationReason:      string(terminationReason),
				SettledProcesses:       settledProcesses,
				Refusals:               refusals,
				GitTransports:          confinement.GitTransports(),
			},
		)
		stamped.Observation = confinement.MergedObservation(stamped.Observation)
		if !out.Running {
			settledProcesses = stamped.Observation.SettledProcesses
		}
		report.BoundaryRefusal = string(stamped.Attribution)
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Facts = tools.ApplyRefusalFacts(tctx.Effects.Out.Facts, stamped)
		}
	}
	return commandOutputResult{commandOutput: out, SettledProcesses: settledProcesses, Network: network, Report: report.WithSandboxRefusals(refusals)}
}

type CommandStopTool struct {
	Registry *bgprocess.Registry
}

func (t *CommandStopTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if t.Registry == nil {
		return "", fmt.Errorf("background registry not configured")
	}
	handle, _ := args["handle"].(string)
	if handle == "" {
		return "", &toolrejection.ToolReject{Code: policycode.BackgroundHandleRequired, Data: map[string]any{}}
	}
	subject, _ := t.Registry.CommandLine(tctx.Identity.SessionID, handle)
	tctx.SetDisplaySubject(subject)
	out, err := t.Registry.Lifecycle.Stop(tctx.Identity.SessionID, handle, bgprocess.TerminationStoppedByAgent)
	if err != nil {
		if errors.Is(err, bgprocess.ErrProcessNotFound) {
			return "", missingCommandHandleReject(t.Registry, tctx.Identity.SessionID, handle)
		}
		return "", err
	}
	encoded, err := literaljson.Marshal(toolkit.ProcessStopResult{
		Handle: handle, StopRequested: out.StopRequested, Running: out.Running, Liveness: out.Liveness, ExitCode: out.ExitCode,
		TerminationReason: string(out.TerminationReason),
	})
	if err != nil {
		return "", fmt.Errorf("command_stop encode: %w", err)
	}
	// The job's completion still delivers refusals this result does not show.
	if out.ExitCode != nil {
		t.Registry.ObserveStopResult(tctx.Identity.SessionID, handle)
	}
	return string(encoded), nil
}

// missingCommandHandleReject picks COMMAND_OUTPUT_NO_LIVE_JOB when nothing is running.
func missingCommandHandleReject(reg *bgprocess.Registry, sessionID, handle string) error {
	data := map[string]any{"handle": handle}
	if reg == nil || !reg.HasRunning(sessionID) {
		return &toolrejection.ToolReject{Code: policycode.CommandOutputNoLiveJob, Data: data}
	}
	return &toolrejection.ToolReject{Code: policycode.BackgroundHandleNotFound, Data: data}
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
		"handles": conflict.Handles, "handles_text": strings.Join(conflict.Handles, ", "),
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
