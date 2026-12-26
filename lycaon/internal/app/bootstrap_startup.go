package app

import (
	"context"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/observability"
	"log/slog"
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
	if err := b.resources.Release(ctx); err != nil {
		slog.ErrorContext(ctx, "the start ended and left parts open", "error", err)
	}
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
