package portablepython

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// settledWorkspace is the workspace of one program. Its files and its session
// databases are settled together.
type settledWorkspace struct {
	*pythondocuments.OverlayAdapter
	settlement *settlement
	// device is nil for a program without session databases.
	device *workspaceDevice

	mu        sync.Mutex
	settled   bool
	databases *DatabaseSettlement
}

// Settle implements pythonruntime.SettledWorkspace. A stop can end it only while
// nothing has changed.
func (w *settledWorkspace) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.settled {
		return nil, nil
	}
	w.settled = true
	var failed error
	if w.device != nil {
		defer w.device.session.cancel()
		if failed = w.device.end(); !clean {
			failed = nil
		}
	}
	databases, report, err := w.settlement.settle(ctx, clean && failed == nil)
	w.databases = databases
	return report, errors.Join(failed, err)
}

// run runs the guest under its own context. A program that never got to its
// settlement ends with nothing saved.
func (w *settledWorkspace) run(ctx, guest context.Context, runtime pythonruntime.Runtime, inv pythonruntime.Invocation) (_ *pythonruntime.ExecutionResult, err error) {
	defer func() {
		_, settleErr := w.Settle(context.WithoutCancel(ctx), false)
		err = errors.Join(err, settleErr)
	}()
	return runtime.Execute(guest, inv)
}

func (s *Service) settlements() *SettlementStore {
	s.receiptStoreMu.RLock()
	defer s.receiptStoreMu.RUnlock()
	return s.settlementStore
}

// replaySettlement reports what a repeated call already did, and returns nil
// when it did nothing yet. On an error the program must not run again.
func replaySettlement(ctx context.Context, req ToolRequest, execution string, settlements *SettlementStore, rootSpecs []pythondocuments.RootSpec) (*ToolResponse, error) {
	record, ok, err := settlements.Load(ctx, execution)
	if err != nil {
		return nil, fmt.Errorf("load settlement %q: %w", execution, err)
	}
	if !ok {
		return nil, nil
	}
	var databases []string
	if len(record.Roots) > 0 && req.Databases.Open != nil {
		access, err := req.Databases.Open(ctx, execution)
		if err != nil {
			return nil, fmt.Errorf("load database authority for settlement replay %q: %w", execution, err)
		}
		if access.Close != nil {
			defer access.Close()
		}
		databases = access.Order
	}
	if err := record.Scope.VerifyReplay(settlementScope(req, rootSpecs, databases)); err != nil {
		return nil, err
	}
	response := &ToolResponse{
		ExecutionID: execution, CleanCompletion: record.Outcome == DatabasePublished,
		Settlement: record.Files, Databases: record.Databases(),
	}
	if !response.CleanCompletion {
		response.ExitCode = 1
	}
	return response, nil
}

// settledWorkspaceFor connects a program with its files, and with the session
// databases it was granted.
func (s *Service) settledWorkspaceFor(
	ctx context.Context,
	req ToolRequest,
	rootSpecs []pythondocuments.RootSpec,
	overlay *pythondocuments.OverlayAdapter,
	observer *pythonadmission.AdmissionObserver,
	inv *pythonruntime.Invocation,
) (*settledWorkspace, error) {
	run := &settlement{
		id: inv.ExecutionID, call: req.Settlement.Call, store: s.settlements(), overlay: overlay, review: req.Settlement.ReviewFiles,
	}
	w := &settledWorkspace{OverlayAdapter: overlay, settlement: run}
	inv.Workspace = w
	var databases []string
	if req.Databases.Open != nil && s.WorkspaceAvailable() && workspaceImportFree(ctx, *inv) {
		access, err := req.Databases.Open(ctx, inv.ExecutionID)
		if err != nil {
			return nil, fmt.Errorf("load database authority: %w", err)
		}
		if len(access.Order) > 0 {
			if access.OperationID == "" {
				access.OperationID = inv.ExecutionID
			}
			if access.Screen == nil {
				access.Screen = s.executionScreener(ctx, req).ScreenText
			}
			session := newWorkspaceSession(ctx, access, inv.StopLatch, observer)
			if session == nil {
				return nil, errors.New("initialize database workspace session: invalid or unauthorized database configuration")
			}
			w.device = &workspaceDevice{session: session}
			run.session = session
			databases = access.Order
			inv.ExtraSysMounts[pythonruntime.WorkspaceMount] = w.device
			inv.DatabaseNamespace = access.Namespace
		}
	}
	run.scope = settlementScope(req, rootSpecs, databases)
	return w, nil
}
