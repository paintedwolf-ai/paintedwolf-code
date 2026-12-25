package promotionstate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

// PlanSources are the host facts a merge plan reads.
type PlanSources struct {
	// Tasks lists a chat's jobs.
	Tasks func(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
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
}

// Open is what the records say about a chat's unlanded results at one moment. It
// holds no way back to the database, so a look at the files keeps nothing open there.
type Open struct {
	SessionID string
	Tasks     []api.WorkerTask
	Lineage   *resultlineage.Lineage
	// Results, Roots and Stored are by job.
	Results map[string]overlayplan.Result
	Roots   map[string][]projectroot.RootRef
	Stored  map[string][]overlayplan.Path
	// Unread joins the stored results the host could not read. The plan holds what
	// their workers reported instead.
	Unread error
}

// Shelved reports a result left unlanded on purpose.
func (o Open) Shelved(jobID string) bool { return o.Results[jobID].Shelved }

// Task finds a job of the chat.
func (o Open) Task(jobID string) *api.WorkerTask {
	at := slices.IndexFunc(o.Tasks, func(task api.WorkerTask) bool { return task.ID == jobID })
	if at < 0 {
		return nil
	}
	return &o.Tasks[at]
}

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
func (m *Service) PlanSources() PlanSources { return m.planSources }

// Read reads what a plan of a chat's results rests on, apart from the project's files.
func (m *Service) Read(ctx context.Context, sessionID string, tasks []api.WorkerTask, from PlanSources) (Open, error) {
	open, err := m.ReadRecords(ctx, sessionID, tasks, from)
	if err != nil {
		return Open{}, err
	}
	return m.WithStored(ctx, open, from), nil
}

// ReadRecords reads what the records say of a chat's results. It opens no stored result.
func (*Service) ReadRecords(ctx context.Context, sessionID string, tasks []api.WorkerTask, from PlanSources) (Open, error) {
	o := Open{SessionID: sessionID, Tasks: tasks, Roots: map[string][]projectroot.RootRef{}}
	if from.Results == nil {
		return o, nil
	}
	var err error
	if o.Results, err = from.Results(ctx, sessionID); err != nil {
		return Open{}, err
	}
	at := slices.IndexFunc(tasks, func(task api.WorkerTask) bool { return o.Results[task.ID].Handle != "" })
	if from.Lineage != nil && at >= 0 {
		if o.Lineage, err = from.Lineage(ctx, tasks[at].ProjectID, sessionID); err != nil {
			return Open{}, err
		}
	}
	for i := range tasks {
		if task := &tasks[i]; from.Roots != nil && task.MergeStatus.IsInFlight() {
			o.Roots[task.ID] = from.Roots(ctx, task)
		}
	}
	return o, nil
}

// WithStored adds the files that the stored results changed. It reads no records.
func (m *Service) WithStored(ctx context.Context, o Open, from PlanSources) Open {
	if from.Stored == nil {
		return o
	}
	known, _ := m.storedPaths.Load(o.SessionID)
	pending := map[storedKey][]overlayplan.Path{}
	defer func() { m.storedPaths.Store(o.SessionID, pending) }()
	o.Stored = map[string][]overlayplan.Path{}
	for i := range o.Tasks {
		task := &o.Tasks[i]
		if !task.MergeStatus.IsInFlight() || o.Results[task.ID].Handle == "" {
			continue
		}
		key := settlementOf(*task)
		paths, ok := known[key]
		if !ok {
			var err error
			if paths, ok, err = from.Stored(ctx, task, o.Roots[task.ID], o.Lineage.CheckpointOf(task.ID)); err != nil {
				o.Unread = errors.Join(o.Unread, fmt.Errorf("read what job %s changed: %w", task.ID, err))
				continue
			}
		}
		if ok {
			pending[key], o.Stored[task.ID] = paths, paths
		}
	}
	return o
}

func (o Open) sources() overlayplan.Sources {
	return overlayplan.Sources{
		Results: o.Results, Lineage: o.Lineage,
		Roots:  func(task api.WorkerTask) []projectroot.RootRef { return o.Roots[task.ID] },
		Stored: func(task api.WorkerTask) ([]overlayplan.Path, bool) { paths, ok := o.Stored[task.ID]; return paths, ok },
	}
}
