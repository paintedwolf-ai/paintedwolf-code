package workeroutcomes

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const maxConsistentReadAttempts = 3

// ReadParent derives a consistent parent-scoped worker reading bounded by
// current workers and unresolved records.
func ReadParent(ctx context.Context, req ReadParentRequest) (ParentReading, error) {
	projectID := strings.TrimSpace(req.ProjectID)
	parentID := strings.TrimSpace(req.CoordinatorSessionID)
	empty := ParentReading{
		ProjectID:            projectID,
		CoordinatorSessionID: parentID,
		Known:                true,
	}
	if parentID == "" || projectID == "" {
		return empty, nil
	}
	if req.Ledger == nil && req.Facts.Records == nil {
		if !req.WorkerEnabled {
			return empty, nil
		}
		uerr := &ReadUnknownError{
			Kind:      ReadUnknownMissingDependencies,
			ProjectID: projectID,
			SessionID: parentID,
			Detail:    "worker ledger and records store are unavailable",
		}
		return ParentReading{
			ProjectID:            projectID,
			CoordinatorSessionID: parentID,
			Known:                false,
			Unknown:              uerr,
		}, uerr
	}

	genReader := resolveGenerationReader(req)
	for attempt := 0; attempt < maxConsistentReadAttempts; attempt++ {
		genBefore, err := readParentGeneration(ctx, genReader, parentID)
		if err != nil {
			return unknownReadFailed(projectID, parentID, "read parent generation", err)
		}
		reading, err := readParentOnce(ctx, req, projectID, parentID, genBefore)
		if err != nil {
			return reading, err
		}
		genAfter, err := readParentGeneration(ctx, genReader, parentID)
		if err != nil {
			return unknownReadFailed(projectID, parentID, "verify parent generation", err)
		}
		if genBefore == genAfter {
			reading.Generation = genBefore
			return reading, nil
		}
	}
	return unknownReadFailed(projectID, parentID, "parent worker generation changed during read", ErrTornWorkerRead)
}

type boundedParentReadsProvider interface {
	BoundedParentReads() any
}

func resolveBoundedLedger(req ReadParentRequest) BoundedParentLedger {
	if req.BoundedLedger != nil {
		return req.BoundedLedger
	}
	if b, ok := req.Ledger.(BoundedParentLedger); ok {
		return b
	}
	if p, ok := req.Ledger.(boundedParentReadsProvider); ok {
		if b, ok := p.BoundedParentReads().(BoundedParentLedger); ok && b != nil {
			return b
		}
	}
	return nil
}

func resolveGenerationReader(req ReadParentRequest) ParentGenerationReader {
	if req.Generations != nil {
		return req.Generations
	}
	if req.Facts.Records != nil {
		return req.Facts.Records
	}
	if req.BoundedLedger != nil {
		if gr, ok := req.BoundedLedger.(ParentGenerationReader); ok {
			return gr
		}
	}
	return taskGenerationReader(req.Ledger)
}

func taskGenerationReader(tasks TaskReader) ParentGenerationReader {
	if gr, ok := tasks.(ParentGenerationReader); ok {
		return gr
	}
	if p, ok := tasks.(boundedParentReadsProvider); ok {
		if gr, ok := p.BoundedParentReads().(ParentGenerationReader); ok && gr != nil {
			return gr
		}
	}
	return nil
}

func readParentGeneration(ctx context.Context, gr ParentGenerationReader, parentID string) (int64, error) {
	if gr == nil {
		return 0, nil
	}
	return gr.ParentGeneration(ctx, parentID)
}

func unknownReadFailed(projectID, parentID, detail string, err error) (ParentReading, error) {
	uerr := &ReadUnknownError{
		Kind:      ReadUnknownReadFailed,
		ProjectID: projectID,
		SessionID: parentID,
		Detail:    detail,
		Err:       err,
	}
	return ParentReading{
		ProjectID:            projectID,
		CoordinatorSessionID: parentID,
		Known:                false,
		Unknown:              uerr,
	}, uerr
}

func readParentOnce(
	ctx context.Context,
	req ReadParentRequest,
	projectID, parentID string,
	generation int64,
) (ParentReading, error) {
	reading := ParentReading{
		ProjectID:            projectID,
		CoordinatorSessionID: parentID,
		Generation:           generation,
		Known:                true,
	}

	pendingDeliveryByJob := map[string]api.WorkerTask{}
	pendingOverlayByJob := map[string]api.WorkerTask{}
	nonTerminalByJob := map[string]api.WorkerTask{}
	if req.Ledger != nil {
		bounded := resolveBoundedLedger(req)
		if bounded != nil {
			pending, err := bounded.ListPendingOutcomesForParent(ctx, projectID, parentID)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "list pending outcomes", err)
			}
			for _, task := range pending {
				pendingDeliveryByJob[task.ID] = task
			}

			overlays, err := bounded.ListPendingOverlaysForParent(ctx, projectID, parentID)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "list pending worker overlays", err)
			}
			for _, task := range overlays {
				if isPendingWriteOverlay(task) {
					pendingOverlayByJob[task.ID] = task
				}
			}
		} else {
			pending, err := req.Ledger.ListPendingOutcomes(ctx)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "list pending outcomes", err)
			}
			for _, task := range pending {
				if task.ProjectID == projectID && task.ParentSessionID == parentID {
					pendingDeliveryByJob[task.ID] = task
				}
			}

			completed, err := req.Ledger.ListBySession(ctx, projectID, parentID, api.WorkerStatusComplete)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "list completed worker overlays", err)
			}
			for _, task := range completed {
				if isPendingWriteOverlay(task) {
					pendingOverlayByJob[task.ID] = task
				}
			}
		}

		activeJobs, err := req.Ledger.ListBySession(
			ctx,
			projectID,
			parentID,
			api.WorkerStatusPending,
			api.WorkerStatusRunning,
			api.WorkerStatusWaiting,
			api.WorkerStatusHeld,
		)
		if err != nil {
			return unknownReadFailed(projectID, parentID, "list active worker jobs", err)
		}
		for _, task := range activeJobs {
			nonTerminalByJob[task.ID] = task
		}
	}

	coveredJobs := map[string]struct{}{}
	workerIndexByID := map[string]int{}
	jobToWorkerIndex := map[string]int{}

	if req.Facts.Records != nil {
		actor := workerrecords.Actor{
			SessionID:   parentID,
			Role:        workerrecords.RoleCoordinator,
			PrincipalID: parentID,
		}
		workers, err := req.Facts.Records.Workers(ctx, actor)
		if err != nil {
			return unknownReadFailed(projectID, parentID, "list parent workers", err)
		}
		for _, w := range workers {
			summary, err := req.Facts.Records.ReadStateSummary(ctx, actor, w.ID)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "read worker "+w.Name, err)
			}
			wr, err := buildRecordWorkerReading(ctx, req, actor, projectID, parentID, w, summary, pendingDeliveryByJob, pendingOverlayByJob)
			if err != nil {
				return unknownReadFailed(projectID, parentID, "resolve worker "+w.Name, err)
			}
			idx := len(reading.Workers)
			reading.Workers = append(reading.Workers, wr)
			workerIndexByID[w.ID] = idx
			if wr.Key.JobID != "" {
				coveredJobs[wr.Key.JobID] = struct{}{}
				jobToWorkerIndex[wr.Key.JobID] = idx
			}
			if summary.LatestResult != nil && summary.LatestResult.JobID != "" {
				jobToWorkerIndex[summary.LatestResult.JobID] = idx
			}
			if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.JobID != "" {
				jobToWorkerIndex[summary.LatestChangedSettled.JobID] = idx
			}
		}

		// Attach any older round's pending delivery or unresolved overlay to its owning worker.
		roundByJob := req.Facts.RoundByJob
		if roundByJob == nil {
			roundByJob = req.Facts.Records.RoundByJob
		}
		if err := attachOlderWorkerJobs(ctx, roundByJob, &reading, workerIndexByID, jobToWorkerIndex, coveredJobs, pendingDeliveryByJob, pendingOverlayByJob); err != nil {
			return unknownReadFailed(projectID, parentID, "resolve older worker rounds", err)
		}
	}

	// Include any unbound non-terminal jobs, pending deliveries, or pending overlays
	// (e.g. ledger-only setups or jobs without a workerrecords row).
	unboundIDs := collectUnboundJobIDs(nonTerminalByJob, pendingDeliveryByJob, pendingOverlayByJob, coveredJobs)
	for _, jobID := range unboundIDs {
		task := pickUnboundTask(jobID, nonTerminalByJob, pendingDeliveryByJob, pendingOverlayByJob)
		wr, err := buildJobWorkerReading(ctx, req, projectID, parentID, task, pendingDeliveryByJob, pendingOverlayByJob)
		if err != nil {
			return unknownReadFailed(projectID, parentID, "resolve unbound job "+jobID, err)
		}
		reading.Workers = append(reading.Workers, wr)
	}

	// Collect parent-wide sorted pending delivery and pending overlay job IDs.
	reading.PendingDeliveryJobs = sortedMapKeys(pendingDeliveryByJob)
	for id, task := range pendingDeliveryByJob {
		if !task.Status.IsTerminal() {
			reading.NonTerminalDeliveryJobs = append(reading.NonTerminalDeliveryJobs, strings.TrimSpace(id))
		}
	}
	sort.Strings(reading.NonTerminalDeliveryJobs)
	reading.PendingOverlayJobs = sortedMapKeys(pendingOverlayByJob)

	// Keep the observed workers available even when they cannot establish idleness.
	for _, w := range reading.Workers {
		if w.Prerequisite.Unreadable {
			reading.Known = false
			reading.Unknown = &ReadUnknownError{
				Kind: ReadUnknownReadFailed, ProjectID: projectID, SessionID: parentID,
				WorkerID: w.Key.WorkerID, Detail: "worker prerequisite is unreadable",
			}
			return reading, reading.Unknown
		}
		if w.RecoveryRequired {
			uerr := &ReadUnknownError{
				Kind:      ReadUnknownRecoveryRequired,
				ProjectID: projectID,
				SessionID: parentID,
				WorkerID:  w.Key.WorkerID,
				Detail:    "worker requires recovery before state can be treated as satisfied",
			}
			reading.Known = false
			reading.Unknown = uerr
			return reading, uerr
		}
	}

	return reading, nil
}

func attachOlderWorkerJobs(
	ctx context.Context,
	roundByJob func(ctx context.Context, jobID string) (workerrecords.Round, bool, error),
	reading *ParentReading,
	workerIndexByID map[string]int,
	jobToWorkerIndex map[string]int,
	coveredJobs map[string]struct{},
	pendingDeliveryByJob map[string]api.WorkerTask,
	pendingOverlayByJob map[string]api.WorkerTask,
) error {
	attach := func(jobID string, isDelivery bool) error {
		idx, ok := jobToWorkerIndex[jobID]
		if !ok {
			round, found, err := roundByJob(ctx, jobID)
			if err != nil {
				return err
			}
			if !found {
				return nil
			}
			idx, ok = workerIndexByID[round.WorkerID]
			if !ok {
				return nil
			}
			jobToWorkerIndex[jobID] = idx
		}
		coveredJobs[jobID] = struct{}{}
		wr := &reading.Workers[idx]
		if isDelivery {
			wr.DeliveryOutstanding = true
			if !slices.Contains(wr.PendingDeliveryJobs, jobID) {
				wr.PendingDeliveryJobs = append(wr.PendingDeliveryJobs, jobID)
				sort.Strings(wr.PendingDeliveryJobs)
			}
		} else {
			wr.Overlay = OverlayPending
			if !slices.Contains(wr.PendingOverlayJobs, jobID) {
				wr.PendingOverlayJobs = append(wr.PendingOverlayJobs, jobID)
				sort.Strings(wr.PendingOverlayJobs)
			}
		}
		return nil
	}
	for jobID := range pendingDeliveryByJob {
		if err := attach(jobID, true); err != nil {
			return err
		}
	}
	for jobID := range pendingOverlayByJob {
		if err := attach(jobID, false); err != nil {
			return err
		}
	}
	return nil
}

func isPendingWriteOverlay(task api.WorkerTask) bool {
	return task.Status == api.WorkerStatusComplete &&
		task.EffectiveScope().IsWrite() &&
		strings.TrimSpace(task.WorkspaceRoot) != "" &&
		task.MergeStatus == api.WorkerMergeStatusPending
}

func collectUnboundJobIDs(
	nonTerminal map[string]api.WorkerTask,
	pendingDelivery map[string]api.WorkerTask,
	pendingOverlay map[string]api.WorkerTask,
	covered map[string]struct{},
) []string {
	seen := map[string]struct{}{}
	for id := range nonTerminal {
		if _, ok := covered[id]; !ok {
			seen[id] = struct{}{}
		}
	}
	for id := range pendingDelivery {
		if _, ok := covered[id]; !ok {
			seen[id] = struct{}{}
		}
	}
	for id := range pendingOverlay {
		if _, ok := covered[id]; !ok {
			seen[id] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func pickUnboundTask(
	jobID string,
	nonTerminal map[string]api.WorkerTask,
	pendingDelivery map[string]api.WorkerTask,
	pendingOverlay map[string]api.WorkerTask,
) api.WorkerTask {
	if t, ok := nonTerminal[jobID]; ok {
		return t
	}
	if t, ok := pendingDelivery[jobID]; ok {
		return t
	}
	return pendingOverlay[jobID]
}

func sortedMapKeys(m map[string]api.WorkerTask) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return out
}
