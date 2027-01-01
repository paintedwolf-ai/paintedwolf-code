package command

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/bgprocess"
)

// missingCommandHandleReject names the command jobs running in the session, or
// says that there are none.
func missingCommandHandleReject(reg *bgprocess.Registry, sessionID, handle string) error {
	var running []string
	for _, job := range reg.ActiveJobs(sessionID) {
		running = append(running, job.Handle)
	}
	code := policycode.BackgroundHandleNotFound
	if len(running) == 0 {
		code = policycode.CommandOutputNoLiveJob
	}
	return &toolrejection.ToolReject{Code: code, Data: toolrejection.WithOpenHandles(map[string]any{"handle": handle}, running)}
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
