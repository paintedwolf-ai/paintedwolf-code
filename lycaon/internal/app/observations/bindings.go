package observations

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workscope"
)

type RepositoryChanges interface{ Changed(context.Context, string) }

func Bind(publisher *events.Publisher, repository RepositoryChanges, service *llm.Service) func(context.Context) error {
	var work workscope.Group
	if service != nil {
		service.Lifecycle = utilityLanePublisher{pub: publisher}
		if service.Utility != nil {
			service.Utility.SetOnChange(func(llm.SlotSnapshot) { publisher.PublishPreflight(context.Background(), preflight.ProbeLiteSlot) })
		}
	}
	releaseFindings := findings.RegisterAppendObserver(workscope.Observer(&work, func(ctx context.Context, ev findings.AppendEvent) {
		if strings.TrimSpace(ev.SessionID) == "" {
			return
		}
		publisher.PublishFindings(ctx, ev.SessionID, findings.BumpRevision(ev.SessionID))
	}))
	releaseRepository := repochange.RegisterObserver(workscope.Observer(&work, func(ctx context.Context, ev repochange.Event) {
		if repository != nil {
			repository.Changed(ctx, ev.ProjectDir)
		}
	}))
	releaseProgress := progress.RegisterWriteObserver(workscope.Observer(&work, func(ctx context.Context, ev progress.WriteEvent) {
		if strings.TrimSpace(ev.SessionID) == "" {
			return
		}
		publisher.PublishProgress(ctx, ev.SessionID, ev.After.DocumentVersion())
	}))
	return func(ctx context.Context) error {
		work.Stop()
		releaseProgress()
		releaseRepository()
		releaseFindings()
		if err := work.Wait(ctx); err != nil {
			return err
		}
		return nil
	}
}
