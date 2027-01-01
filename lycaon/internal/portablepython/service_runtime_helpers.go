package portablepython

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (s *Service) executePreview(
	ctx context.Context,
	req ToolRequest,
	execID string,
	overlay *pythondocuments.OverlayAdapter,
	observer *pythonadmission.AdmissionObserver,
	stopLatch *pythonruntime.StopLatch,
	memAdm *pythonadmission.MemoryEvidenceStore,
	memDoc *pythondocuments.EvidenceLog,
) (*ToolResponse, error) {
	var screenDisplay func(string) string
	if s.screener != nil {
		screenDisplay = func(raw string) string {
			screened, _ := s.screener.ScreenText(raw)
			return screened
		}
	}
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID:   execID,
		CallID:        req.CallID,
		CWD:           req.CWD,
		Args:          req.Args,
		Workspace:     overlay,
		Observer:      observer,
		JobRegistry:   s.jobRegistry,
		StopLatch:     stopLatch,
		Clock:         s.clock,
		Evidence:      memAdm,
		ScreenDisplay: screenDisplay,
	})
	if err != nil {
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			Stop:              stopLatch.Stop(),
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	rec := pl.Record()
	s.lifecycleMu.Lock()
	if s.closing {
		s.lifecycleMu.Unlock()
		_ = pl.Stop(context.WithoutCancel(ctx))
		return nil, pythonruntime.ErrRuntimeClosed
	}
	if s.activePreviews == nil {
		s.activePreviews = make(map[string]*pythonadmission.PreviewListener)
	}
	s.activePreviews[rec.JobID] = pl
	s.lifecycleMu.Unlock()
	resp := &ToolResponse{
		ExecutionID:       execID,
		ExitCode:          0,
		CleanCompletion:   true,
		Stdout:            fmt.Sprintf("Serving preview %s on http://%s (directory: %s)\n", rec.JobID, rec.Address, rec.Directory),
		Preview:           pl,
		PreviewRecord:     &rec,
		AdmissionEvidence: memAdm,
		DocumentEvidence:  memDoc,
	}
	return resp, nil
}

func applyDefaultLimits(in pythonruntime.ResourceLimits) pythonruntime.ResourceLimits {
	out := in
	if out.Timeout <= 0 {
		out.Timeout = defaultExecutionTimeout
	}
	if out.MaxMemoryPages == 0 {
		out.MaxMemoryPages = DefaultMaxMemoryPages
	}
	if out.MaxGuestWork == 0 {
		out.MaxGuestWork = DefaultMaxGuestWork
	}
	if out.MaxHostWork == 0 {
		out.MaxHostWork = DefaultMaxHostWork
	}
	if out.MaxOutputBytes <= 0 {
		out.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if out.MaxStagedBytes <= 0 {
		out.MaxStagedBytes = DefaultMaxStagedBytes
	}
	return out
}

func (s *Service) executePipModule(execID string, args []string, managedRequestHelp bool) (*ToolResponse, error) {
	pipRes, err := pythoncatalog.ExecuteReadOnlyPip(s.catalogManifest, args, managedRequestHelp)
	if err != nil {
		return nil, err
	}
	return &ToolResponse{
		ExecutionID:     execID,
		ExitCode:        pipRes.ExitStatus,
		CleanCompletion: pipRes.ExitStatus == 0,
		Stdout:          pipRes.Stdout,
		Stderr:          pipRes.Stderr,
		Diagnostic:      pipRes.Diagnostic,
	}, nil
}

// DocumentStore returns the store in which the changes of req are made.
func (req ToolRequest) DocumentStore() pythondocuments.DocumentStore {
	store, _ := buildDocumentStore(req)
	return store
}

func buildDocumentStore(req ToolRequest) (pythondocuments.DocumentStore, []pythondocuments.RootSpec) {
	if req.Store != nil {
		return req.Store, req.RootSpecs
	}
	if len(req.Roots) == 0 {
		mem := pythondocuments.NewMemoryDocumentStore()
		specs := req.RootSpecs
		if len(specs) == 0 {
			specs = []pythondocuments.RootSpec{{
				ID:       "default",
				Label:    "workspace",
				Default:  true,
				ReadOnly: req.ReadOnly,
			}}
		}
		return mem, specs
	}
	store := pythondocuments.NewHostDocumentStore(req.Roots, req.Editor, req.MutationDoor)
	specs := req.RootSpecs
	if len(specs) == 0 {
		specs = make([]pythondocuments.RootSpec, 0, len(req.Roots))
		for i, r := range req.Roots {
			id := r.ID
			if id == "" {
				id = "default"
			}
			var guestPath string
			if strings.TrimSpace(r.Dir) != "" {
				guestPath = filepath.ToSlash(filepath.Clean(r.Dir))
			}
			specs = append(specs, pythondocuments.RootSpec{
				ID:        id,
				Label:     id,
				Branch:    r.Branch,
				GuestPath: guestPath,
				Folding:   layeredfs.ProbeNameFolding(r.Dir),
				Default:   i == 0,
				ReadOnly:  r.ReadOnly,
			})
		}
	}
	return store, specs
}

// mountSharedTemp opens the shared temporary folder of a program that may write
// to it. Without one the folder is nil and the path empty.
func mountSharedTemp(req ToolRequest) (*pythonruntime.ConfinedTempFS, string, func(), error) {
	dir := req.TempLayout.SharedTempDir
	mayWrite := !req.ReadOnly && (req.AllowedEffects == nil || req.AllowedEffects.AllowMutation)
	if !req.TempLayout.AllowSharedTemp || dir == "" || !mayWrite {
		return nil, "", func() {}, nil
	}
	folder, cleanup, err := openPinnedSharedTemp(filepath.FromSlash(dir))
	if err != nil {
		return nil, "", nil, fmt.Errorf("open shared temp directory: %w", err)
	}
	return folder, dir, cleanup, nil
}

func openPinnedSharedTemp(sharedTempHostDir string) (*pythonruntime.ConfinedTempFS, func(), error) {
	cleanTemp := filepath.Clean(sharedTempHostDir)
	parentDir := filepath.Dir(cleanTemp)
	childName := filepath.Base(cleanTemp)
	if parentDir == "" || childName == "" || childName == "." || childName == ".." || childName == string(filepath.Separator) {
		return nil, nil, fmt.Errorf("invalid shared temp path %q", sharedTempHostDir)
	}
	parentInfo, err := os.Lstat(parentDir)
	if err != nil {
		return nil, nil, err
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return nil, nil, fmt.Errorf("shared temp parent %q is not a regular directory", parentDir)
	}
	parentDev, parentIno, hasParentID := fspath.StatDevIno(parentInfo)

	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return nil, nil, err
	}
	childInfo, err := parentRoot.Lstat(childName)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := parentRoot.Mkdir(childName, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			_ = parentRoot.Close()
			return nil, nil, mkErr
		}
		childInfo, err = parentRoot.Lstat(childName)
	}
	if err != nil {
		_ = parentRoot.Close()
		return nil, nil, err
	}
	if childInfo.Mode()&os.ModeSymlink != 0 || !childInfo.IsDir() {
		_ = parentRoot.Close()
		return nil, nil, fmt.Errorf("shared temp %q is not a regular directory", cleanTemp)
	}
	childDev, childIno, hasChildID := fspath.StatDevIno(childInfo)

	childRoot, err := parentRoot.OpenRoot(childName)
	if err != nil {
		_ = parentRoot.Close()
		return nil, nil, err
	}

	checkFresh := func() error {
		curParent, perr := os.Lstat(parentDir)
		if perr != nil || curParent.Mode()&os.ModeSymlink != 0 || !curParent.IsDir() {
			return os.ErrPermission
		}
		if hasParentID {
			d, i, ok := fspath.StatDevIno(curParent)
			if !ok || d != parentDev || i != parentIno {
				return os.ErrPermission
			}
		}
		curChild, cerr := parentRoot.Lstat(childName)
		if cerr != nil || curChild.Mode()&os.ModeSymlink != 0 || !curChild.IsDir() {
			return os.ErrPermission
		}
		if hasChildID {
			d, i, ok := fspath.StatDevIno(curChild)
			if !ok || d != childDev || i != childIno {
				return os.ErrPermission
			}
		}
		return nil
	}

	ctfs := pythonruntime.NewConfinedTempFSFromRoot(cleanTemp, childRoot, false, checkFresh)
	cleanup := func() {
		_ = ctfs.Close()
		_ = parentRoot.Close()
	}
	return ctfs, cleanup, nil
}

func catalogModeToRuntimeMode(m pythoncatalog.ExecutionMode) pythonruntime.ExecutionMode {
	switch m {
	case pythoncatalog.ModeCode:
		return pythonruntime.ModeCode
	case pythoncatalog.ModeScript:
		return pythonruntime.ModeScript
	case pythoncatalog.ModeModule:
		return pythonruntime.ModeModule
	case pythoncatalog.ModeStdin:
		return pythonruntime.ModeStdin
	default:
		return pythonruntime.ExecutionMode(m)
	}
}

// runtimePrepareTimeout bounds shared runtime preparation independently of the
// guest execution timeout so a hanging Prepare always ends.
const runtimePrepareTimeout = 5 * time.Minute

var errRuntimePrepareTimedOut = errors.New("runtime preparation timed out")

type runtimePreparer interface {
	Prepare(ctx context.Context, metered bool) error
}

func (s *Service) prepareAndLimitRunTime(ctx context.Context, stopLatch *pythonruntime.StopLatch, limits *pythonruntime.ResourceLimits, end context.CancelCauseFunc) (context.Context, error) {
	if stopLatch == nil || !stopLatch.Stopped() {
		if p, ok := s.runtime.(runtimePreparer); ok {
			prepCtx, cancelPrep := context.WithCancelCause(ctx)
			prepCtx, stopPrepBudget := limitRunTimeWithCause(prepCtx, s.workClock, runtimePrepareTimeout, cancelPrep, errRuntimePrepareTimedOut)
			err := p.Prepare(prepCtx, limits.MaxGuestWork > 0)
			stopPrepBudget()
			prepErr := prepCtx.Err()
			prepCause := context.Cause(prepCtx)
			cancelPrep(nil)
			if err != nil {
				return nil, err
			}
			if prepErr != nil {
				if ctx.Err() == nil && prepCause != nil {
					end(prepCause)
				}
				return ctx, nil
			}
		}
	}
	ctx = limitRunTime(ctx, s.workClock, limits.Timeout, end)
	limits.Timeout = 0
	return ctx, nil
}

// limitRunTime ends ctx once the program has run for limit. Time waiting for a
// person to answer an approval does not count.
func limitRunTime(ctx context.Context, clock personwait.Clock, limit time.Duration, end context.CancelCauseFunc) context.Context {
	limited, _ := limitRunTimeWithCause(ctx, clock, limit, end, context.DeadlineExceeded)
	return limited
}

func limitRunTimeWithCause(ctx context.Context, clock personwait.Clock, limit time.Duration, end context.CancelCauseFunc, cause error) (context.Context, func()) {
	limited, budget := personwait.Limit(ctx, clock, limit, func() {})
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopCh)
			budget.Close()
		})
	}
	go func() {
		defer budget.Close()
		select {
		case <-budget.Expired():
			select {
			case <-stopCh:
			default:
				end(cause)
			}
		case <-stopCh:
		case <-ctx.Done():
		}
	}()
	return limited, stop
}
