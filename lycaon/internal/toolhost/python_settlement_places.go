package toolhost

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

// PythonChangePlaces finds the sessions whose Python changes a stop of the
// engine left unfinished.
type PythonChangePlaces struct {
	// ToolContext builds the context of a session's calls under a profile.
	ToolContext func(ctx context.Context, sessionID, profile string) (tools.ToolContext, error)
	Databases   func(ctx context.Context, sessionID string) (workspace.Placer, error)
}

// BindPythonChanges sets where unfinished Python changes are finished.
func (r *CommandServices) BindPythonChanges(places PythonChangePlaces) {
	svc := r.PortablePython()
	if svc == nil {
		return
	}
	svc.Settlements().SetPlaces(portablepython.SettlementPlaces{
		Databases: func(ctx context.Context, record portablepython.SettlementRecord) (workspace.Placer, error) {
			return places.Databases(ctx, record.Scope.SessionID)
		},
		Files: func(ctx context.Context, record portablepython.SettlementRecord) (pythondocuments.DocumentStore, error) {
			tc, err := places.ToolContext(ctx, record.Scope.SessionID, record.Call.Profile)
			if err != nil {
				return nil, err
			}
			tc.Identity.ToolCallID, tc.Identity.MessageID, tc.Identity.UserTurn = record.Call.ToolCallID, record.Call.MessageID, record.Call.Turn
			_, boundary, http, secrets := r.pythonRunner.snapshot()
			request, _ := portablePythonRequest(ctx, boundary, http, secrets, tc, "python", false, &pythonProtectedPaths{recorded: true})
			if len(request.Roots) == 0 {
				return nil, fmt.Errorf("session %s has no project folder: %w", record.Scope.SessionID, portablepython.ErrSettlementPlaceGone)
			}
			if door, ok := request.MutationDoor.(*native.PythonMutationDoor); ok {
				door.Taken().FinishDecided()
			}
			return request.DocumentStore(), nil
		},
	})
}

// FinishPythonChanges makes the changes that a stop of the engine left.
func (r *CommandServices) FinishPythonChanges(ctx context.Context) error {
	svc := r.PortablePython()
	if svc == nil {
		return nil
	}
	return svc.Settlements().Resume(ctx, "")
}

// InterruptedChanges reports what became of the changes of a call that has no
// answer, or nil when it made none.
func (r *CommandServices) InterruptedChanges(ctx context.Context, tool, sessionID, toolCallID string) (*toolrejection.ToolReject, error) {
	svc := r.PortablePython()
	if svc == nil {
		return nil, nil
	}
	records, err := svc.Settlements().ForCall(ctx, sessionID, toolCallID)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	programs := make([]programChanges, len(records))
	var saved int64
	for i, record := range records {
		programs[i] = programChanges{databases: record.Databases(), files: record.Files}
		saved += programs[i].saved()
	}
	if stop := missingChangesStop(tool, programs...); stop != nil {
		return stop, nil
	}
	if saved == 0 {
		return nil, nil
	}
	return &toolrejection.ToolReject{Code: policycode.ToolOwnerInterrupted, Data: map[string]any{"tool": tool, "changes_saved": saved}}, nil
}

// StoredResult returns the output of a completed call, as its program stored it,
// or the files and databases the call changed.
func (r *CommandServices) StoredResult(ctx context.Context, sessionID string, receipt api.InvocationReceipt) (output string, changed []string, err error) {
	if programs := r.programs(); programs != nil && programs.Recorder != nil {
		program, err := programs.Recorder.ProgramForReceipt(ctx, sessionID, receipt.ID)
		if err == nil {
			stored, err := programs.ReceiptResult(ctx, sessionID, program)
			return stored.Result, nil, err
		}
		if !errors.Is(err, invocation.ErrProgramNotFound) {
			return "", nil, err
		}
	}
	python := r.PortablePython()
	if python == nil {
		return "", nil, nil
	}
	records, err := python.Settlements().ForCall(ctx, sessionID, receipt.ToolCallID)
	for _, record := range records {
		changed = append(changed, programChanges{databases: record.Databases(), files: record.Files}.names()...)
	}
	return "", sortedCompact(changed), err
}
