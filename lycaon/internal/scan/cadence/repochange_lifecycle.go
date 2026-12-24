package cadence

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workscope"
)

// ObserveRepochange registers repository notifications until the returned drain completes.
func (c *Service) ObserveRepochange() func(context.Context) error {
	if c == nil {
		return func(context.Context) error { return nil }
	}
	var work workscope.Group
	unregister := repochange.RegisterObserver(workscope.Observer(&work, c.noteRepositoryWrites))
	return func(ctx context.Context) error {
		work.Stop()
		unregister()
		return work.Wait(ctx)
	}
}

func (c *Service) noteRepositoryWrites(ctx context.Context, event repochange.Event) {
	if event.Kind != repochange.WorktreeChanged || len(event.Paths) == 0 {
		return
	}
	if err := c.NoteWrites(ctx, event.ProjectDir, event.Paths); err != nil {
		slog.WarnContext(ctx, "scan cadence note writes", "path", event.ProjectDir, "error", err)
	}
}
