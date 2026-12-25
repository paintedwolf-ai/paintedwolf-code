package promotionstate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

// PlanSources are the host facts a merge plan reads.
type PlanSources struct {
	// Results maps each job with unlanded changes to its result.
	Results func(ctx context.Context, sessionID string) (map[string]overlayplan.Result, error)
	// Roots are the roots a job's paths are spelled against.
	Roots func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	// Stored lists the files the host stored a settled job's result as changing.
	// ok is false when the host holds no list.
	// round is the checkpoint the job's round published, or empty.
	Stored func(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round string) (paths []overlayplan.Path, ok bool, err error)
	// Lineage reads what each result of a chat carries.
	Lineage func(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error)
	// Judge says how the results of one plan merge now.
	Judge Judge
}

// Judge reads how each of a chat's open results merges with the project and
// with the others.
type Judge func(OpenResults) JudgeResult

// JudgeResult reads how one of them merges.
type JudgeResult func(ctx context.Context, task *api.WorkerTask) (overlayplan.Judgement, error)

// OpenResults are the results of one plan.
type OpenResults struct {
	SessionID string
	Lineage   *resultlineage.Lineage
	Tasks     []api.WorkerTask
	Shelved   func(jobID string) bool
	Files     JudgedFiles
}

// JudgedFiles is which files of a result a plan has judged.
type JudgedFiles int

const (
	// NoFiles leaves the order to what results build on.
	NoFiles JudgedFiles = iota
	// SharedFiles are those that landing another open result may touch. They alone
	// decide the order, so a result that shares none costs no merge.
	SharedFiles
	// AllFiles adds which files of a result merge cleanly.
	AllFiles
	// Landings adds whether each result would land now, as its landing decides it.
	Landings
)

// storedKey names one settlement of a job. What the host stored for it never
// changes, so a session's plans read each pending result's files once.
type storedKey struct {
	jobID   string
	settled time.Time
}

func settlementOf(task api.WorkerTask) storedKey {
	key := storedKey{jobID: task.ID}
	if task.CompletedAt != nil {
		key.settled = task.CompletedAt.UTC()
	}
	return key
}

// SetPlanSources names the facts merge plans read.
func (m *Service) SetPlanSources(s PlanSources) { m.planSources = s }

// PlanSources returns the facts merge plans read.
func (m *Service) PlanSources() PlanSources {
	from := m.planSources
	from.Judge = m.judge
	return from
}

// SetJudge names what says how results merge.
func (m *Service) SetJudge(judge Judge) { m.judge = judge }

// Plan plans the landing of the unlanded results among tasks. unread joins the
// stored results the host could not read; the plan holds what their workers
// reported instead.
func (m *Service) Plan(ctx context.Context, sessionID string, tasks []api.WorkerTask, from PlanSources, files JudgedFiles) (plan overlayplan.Plan, unread, err error) {
	if from.Results == nil {
		return overlayplan.Plan{}, nil, nil
	}
	results, err := from.Results(ctx, sessionID)
	if err != nil {
		return overlayplan.Plan{}, nil, err
	}
	src := overlayplan.Sources{Results: results}
	if roots := from.Roots; roots != nil {
		src.Roots = func(task api.WorkerTask) []projectroot.RootRef { return roots(ctx, &task) }
	}
	if stored := from.Stored; stored != nil {
		known, _ := m.storedPaths.Load(sessionID)
		pending := map[storedKey][]overlayplan.Path{}
		defer func() { m.storedPaths.Store(sessionID, pending) }()
		src.Stored = func(task api.WorkerTask) ([]overlayplan.Path, bool) {
			key := settlementOf(task)
			paths, ok := known[key]
			if !ok {
				var readErr error
				var roots []projectroot.RootRef
				if src.Roots != nil {
					roots = src.Roots(task)
				}
				if paths, ok, readErr = stored(ctx, &task, roots, src.Lineage.CheckpointOf(task.ID)); readErr != nil {
					unread = errors.Join(unread, fmt.Errorf("read what job %s changed: %w", task.ID, readErr))
					return nil, false
				}
				if !ok {
					return nil, false
				}
			}
			pending[key] = paths
			return paths, true
		}
	}
	at := slices.IndexFunc(tasks, func(task api.WorkerTask) bool { return results[task.ID].Handle != "" })
	if from.Lineage != nil && at >= 0 {
		if src.Lineage, err = from.Lineage(ctx, tasks[at].ProjectID, sessionID); err != nil {
			return overlayplan.Plan{}, nil, err
		}
	}
	if files != NoFiles && from.Judge != nil && src.Lineage != nil {
		judge := from.Judge(OpenResults{
			SessionID: sessionID, Lineage: src.Lineage, Tasks: tasks, Files: files,
			Shelved: func(jobID string) bool { return results[jobID].Shelved },
		})
		src.JudgeUnshared, src.JudgeLandings = files != SharedFiles, files == Landings
		src.Judge = func(task api.WorkerTask) (overlayplan.Judgement, error) { return judge(ctx, &task) }
	}
	plan = overlayplan.Build(sessionID, tasks, src)
	return plan, unread, nil
}

// MergePlan is the landing plan as clients and the board read it.
func (m *Service) MergePlan(files JudgedFiles) func(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return func(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
		plan, unread, err := m.Plan(ctx, sessionID, tasks, m.PlanSources(), files)
		if err != nil {
			slog.WarnContext(ctx, "name results for the merge plan", "session_id", sessionID, "error", err)
			return nil
		}
		if unread != nil {
			slog.WarnContext(ctx, "plan from reported paths", "session_id", sessionID, "error", unread)
		}
		for _, e := range plan.Entries {
			if e.Unjudged != nil {
				slog.WarnContext(ctx, "judge how a result merges", "session_id", sessionID, "job_id", e.JobID, "error", e.Unjudged)
			}
		}
		wire := plan.Wire()
		if len(wire.Entries) == 0 {
			return nil
		}
		return &wire
	}
}
