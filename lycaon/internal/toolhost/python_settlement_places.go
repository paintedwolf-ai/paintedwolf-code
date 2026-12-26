package toolhost

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
		Files: func(ctx context.Context, record portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
			tc, err := places.ToolContext(ctx, record.Scope.SessionID, record.Call.Profile)
			if err != nil {
				return portablepython.SettlementFiles{}, err
			}
			tc.Identity.ToolCallID, tc.Identity.MessageID, tc.Identity.UserTurn = record.Call.ToolCallID, record.Call.MessageID, record.Call.Turn
			_, boundary, http, secrets := r.pythonRunner.snapshot()
			request, layout := buildPortablePythonRequest(ctx, boundary, http, secrets, tc, "python", false)
			readyRoots := make(map[string]bool, len(request.Roots))
			for _, root := range request.Roots {
				readyRoots[root.ID] = true
			}
			knownRoots := make(map[string]bool, len(tc.Source.Roots)+2)
			for _, root := range tc.Source.Roots {
				if !root.Outside && root.ID != "" {
					knownRoots[root.ID] = true
				}
			}
			if strings.TrimSpace(tc.Host.SessionScratchDir) != "" {
				knownRoots[projectroot.VirtualScratchLabel] = true
			}
			if strings.TrimSpace(tc.Host.SessionOutputDir) != "" {
				knownRoots[projectroot.VirtualOutputLabel] = true
			}
			return portablepython.SettlementFiles{
				Store: request.DocumentStore(),
				RootState: func(rootID string) portablepython.SettlementRootState {
					if readyRoots[rootID] {
						return portablepython.SettlementRootReady
					}
					if layout.UnavailableRoots[rootID] != nil || knownRoots[rootID] {
						return portablepython.SettlementRootUnavailable
					}
					return portablepython.SettlementRootGone
				},
			}, nil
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
