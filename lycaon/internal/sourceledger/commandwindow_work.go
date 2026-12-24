package sourceledger

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/workscope"
)

// windowWork holds the passes a window runs, so that the ledger or the window's project can
// end them. A caller that waits for one has detached it from its own cancellation.
type windowWork struct {
	all      workscope.Group
	mu       sync.Mutex
	projects map[string]*workscope.Group
}

func (w *windowWork) begin(ctx context.Context, projectID string) (context.Context, func(), error) {
	all, finishAll, err := w.all.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return nil, nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.projects == nil {
		w.projects = make(map[string]*workscope.Group)
	}
	project := w.projects[projectID]
	if project == nil {
		project = &workscope.Group{}
		w.projects[projectID] = project
	}
	work, finish, err := project.Begin(all)
	if err != nil {
		finishAll()
		return nil, nil, err
	}
	return work, func() { finish(); finishAll() }, nil
}

// Stop refuses new passes and cancels running ones. The next boot ends the windows they leave
// running.
func (s *Commands) Stop() { s.background.all.Stop() }

// Close stops passes and waits for them to end.
func (s *Commands) Close(ctx context.Context) error {
	s.Stop()
	return s.background.all.Wait(ctx)
}

// EndProjectPasses cancels a project's passes and waits for them to end.
// Windows opened afterwards are unaffected, so a removal that fails can be retried.
func (s *Commands) EndProjectPasses(ctx context.Context, projectID string) error {
	s.background.mu.Lock()
	project := s.background.projects[projectID]
	delete(s.background.projects, projectID)
	s.background.mu.Unlock()
	if project == nil {
		return nil
	}
	project.Stop()
	return project.Wait(ctx)
}
