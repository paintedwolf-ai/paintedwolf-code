package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/observability"
)

type startupBootstrap struct {
	ctx       context.Context
	cfg       configuration.Config
	logger    *slog.Logger
	resources *runtimeResources
	recovery  *bootrecovery.Registry
	addr      string
}

func (b *startupBootstrap) closeFailedBuild(ctx context.Context) {
	_ = b.resources.Close(ctx)
}

func (b *startupBootstrap) initObservability() error {
	var err error
	b.logger = observability.NewServeLogger()
	slog.SetDefault(b.logger)

	b.addr, err = b.cfg.ResolveListenAddr()
	if err != nil {
		return err
	}
	return nil
}

// settleStagedFiles ends what a stopped engine left hidden in projects, and
// notes what this one will put there. A failure must not keep the app from
// starting: a note that was not settled waits for the next start.
func (b *startupBootstrap) settleStagedFiles(stateFolder string) error {
	notes := enginepaths.StagedNotesUnder(stateFolder)
	kept, err := fseffect.SettleStaged(notes)
	for _, file := range kept {
		b.logger.WarnContext(b.ctx, "kept another program's file", "path", file.Path, "target", file.Target)
	}
	end, keepErr := fseffect.KeepStagedNotes(notes, stateFolder, enginepaths.AgentWorkspaceRootsUnder(stateFolder)...)
	if err = errors.Join(err, keepErr); err != nil {
		b.logger.ErrorContext(b.ctx, "settle staged files", "error", err)
	}
	if keepErr == nil {
		b.resources.Track("staged-files", 170, func(context.Context) error { return end() })
	}
	return nil
}
