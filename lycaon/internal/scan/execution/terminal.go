package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func (r *Runner) cancel(ctx context.Context, job *api.CodeScan, reason string) {
	r.cancelWithCode(ctx, job, "SCAN_CANCELED", reason)
}

func (r *Runner) cancelWithCode(ctx context.Context, job *api.CodeScan, code, reason string) {
	if r == nil || r.runs == nil || job == nil {
		return
	}
	ctx, stop := terminalCallbackContext(ctx)
	defer stop()
	won, err := r.runs.FinalizeFailure(ctx, job, api.CodeScanStatusCanceled, code, reason)
	if err != nil {
		slog.ErrorContext(ctx, "record scan cancellation", "scan_id", job.ID, "error", err)
		return
	}
	if !won {
		return
	}
	job.Status = api.CodeScanStatusCanceled
	job.Error = reason
	job.FailureCode = code
	job.CoverageStatus = api.ScanCoverageUnavailable
	now := time.Now().UTC()
	job.CompletedAt = &now
	r.notifyTerminal(ctx, job)
}

func (r *Runner) markCompleteWithAuthority(ctx context.Context, job *api.CodeScan, result *scanoutput.Result, findings []api.SecurityFinding, warnings []api.ScanWarning, coverage api.ScanCoverageStatus) (bool, error) {
	if r == nil || r.runs == nil {
		return false, errors.New("scan runner: store required")
	}
	spillCap := r.ResultSpillBytes
	if spillCap <= 0 {
		raw, err := literaljson.Marshal(result)
		if err != nil {
			return false, err
		}
		return r.runs.FinalizeCompleteJSON(ctx, job, raw, findings, warnings, coverage)
	}
	evidenceRoot := r.hostDataDir(ctx, job)
	if evidenceRoot == "" {
		raw, err := literaljson.Marshal(result)
		if err != nil {
			return false, err
		}
		return r.runs.FinalizeCompleteJSON(ctx, job, raw, findings, warnings, coverage)
	}
	_ = os.MkdirAll(evidenceRoot, 0o700)
	spillDir := filepath.Join(evidenceRoot, scanbase.ScanResultSpillDir)
	raw, err := scanbase.SpillResultJSON(result, spillCap, spillDir, job.ID)
	if err != nil {
		return false, err
	}
	return r.runs.FinalizeCompleteJSON(ctx, job, raw, findings, warnings, coverage)
}

// failTerminal records a terminal failure without retry.
func (r *Runner) failTerminal(ctx context.Context, job *api.CodeScan, cause error) {
	if r == nil || job == nil || cause == nil {
		return
	}
	if ctx.Err() != nil {
		if r.Settings != nil && !r.Settings.Effective().Enabled {
			r.cancel(ctx, job, scannersDisabledReason)
			return
		}
		r.cancelWithCode(ctx, job, scanbase.FailureInterrupted, "scan interrupted")
		return
	}
	ctx, stop := terminalCallbackContext(ctx)
	defer stop()
	won, err := r.runs.FinalizeFailure(ctx, job, api.CodeScanStatusFailed, scanbase.FailureSourceUnavailable, cause.Error())
	if err != nil || !won {
		return
	}
	job.Status = api.CodeScanStatusFailed
	job.Error = cause.Error()
	job.FailureCode = scanbase.FailureSourceUnavailable
	job.CoverageStatus = api.ScanCoverageUnavailable
	r.notifyTerminal(ctx, job)
}

func (r *Runner) fail(ctx context.Context, job *api.CodeScan, cause error) {
	r.failWithCode(ctx, job, scanbase.FailureEngine, cause)
}

func (r *Runner) failWithCode(ctx context.Context, job *api.CodeScan, code string, cause error) {
	if ctx.Err() != nil {
		if r.Settings != nil && !r.Settings.Effective().Enabled {
			r.cancel(ctx, job, scannersDisabledReason)
			return
		}
		r.cancelWithCode(ctx, job, scanbase.FailureInterrupted, "scan interrupted")
		return
	}
	ctx, stop := terminalCallbackContext(ctx)
	defer stop()
	if cause == nil {
		cause = errors.New("scan failed")
	}
	won, err := r.runs.FinalizeFailure(ctx, job, api.CodeScanStatusFailed, code, cause.Error())
	if err != nil {
		slog.ErrorContext(ctx, "record scan failure", "scan_id", job.ID, "error", err)
		return
	}
	if !won {
		// Another terminal writer settled the scan.
		return
	}
	job.Status = api.CodeScanStatusFailed
	job.Error = cause.Error()
	job.FailureCode = code
	job.CoverageStatus = api.ScanCoverageUnavailable
	r.notifyTerminal(ctx, job)
}

func (r *Runner) timeout(ctx context.Context, job *api.CodeScan, policy scancatalog.RuntimePolicy) {
	ctx, stop := terminalCallbackContext(ctx)
	defer stop()
	message := fmt.Sprintf("scanner exceeded hard runtime limit of %s", time.Duration(policy.HardLimitSec)*time.Second)
	won, err := r.runs.FinalizeFailure(ctx, job, api.CodeScanStatusTimedOut, scanbase.FailureTimeout, message)
	if err != nil || !won {
		return
	}
	job.Status = api.CodeScanStatusTimedOut
	job.Error = message
	job.FailureCode = scanbase.FailureTimeout
	job.CoverageStatus = api.ScanCoverageUnavailable
	if updated, getErr := r.reads.Get(ctx, job.ID); getErr == nil && updated != nil {
		r.notifyTerminal(ctx, updated)
		return
	}
	r.notifyTerminal(ctx, job)
}

// hostDataDir uses the project ID when available and a path key otherwise.
func (r *Runner) hostDataDir(ctx context.Context, job *api.CodeScan) string {
	if r == nil || job == nil {
		return ""
	}
	if r.Events != nil {
		if id, ok := events.ResolvedProjectID(ctx, r.Events.Lookup, job.CanonicalPath); ok {
			return project.HostDataDir(r.DataDir, id)
		}
	}
	return project.PathKeyedHostDataDir(r.DataDir, job.CanonicalPath)
}

func (r *Runner) workerSource(ctx context.Context, job *api.CodeScan) (*scanbase.WorkerSource, error) {
	if r == nil || r.reads == nil || job == nil {
		return nil, nil
	}
	return r.reads.WorkerSource(ctx, job.ID)
}

func (r *Runner) notifyTerminal(ctx context.Context, job *api.CodeScan) {
	if r == nil || r.OnTerminal == nil || job == nil {
		return
	}
	callbackCtx, cancel := terminalCallbackContext(ctx)
	defer cancel()
	worker, err := r.workerSource(callbackCtx, job)
	if err != nil {
		slog.WarnContext(callbackCtx, "read scan worker source before terminal notification", "scan_id", job.ID, "error", err)
		return
	}
	if worker != nil {
		return
	}
	r.OnTerminal(callbackCtx, *job)
}

func (r *Runner) notifyTerminalForWorker(ctx context.Context, job *api.CodeScan, worker *scanbase.WorkerSource) {
	if r == nil || r.OnTerminal == nil || job == nil || worker != nil {
		return
	}
	callbackCtx, cancel := terminalCallbackContext(ctx)
	defer cancel()
	r.OnTerminal(callbackCtx, *job)
}

func terminalCallbackContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), terminalCallbackTimeout)
}
