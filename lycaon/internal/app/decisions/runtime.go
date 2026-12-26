package decisions

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/bialy"
	"log/slog"
)

type Runtime struct {
	Decider decide.Decider
	Rerank  decide.Reranker
	owned   *bialy.Client
}

// Load selects the configured decision engine and its ranking policies.
func (b *Runtime) Load(override decide.Decider, cfg bialy.Config) error {
	catalog, err := decide.LoadCatalog()
	if err != nil {
		return fmt.Errorf("decision catalog: %w", err)
	}
	if override != nil {
		b.Decider = override
	} else {
		cfg.Qualify = catalog.Engine.Reference
		if turns, err := turnload.LoadCatalog(); err == nil {
			cfg.HeadMaxLen = turns.State.HeadTokens
		}
		b.owned = bialy.New(cfg)
		b.Decider = b.owned
	}
	b.Rerank = decide.Reranker{Decider: b.Decider, Policies: catalog.Policies}
	return nil
}

// Close ends the decision process of this runtime, one that is just starting included.
func (b *Runtime) Close(ctx context.Context) error {
	return b.owned.Close(ctx)
}

func (b *Runtime) Warmer() (interface{ Warm(context.Context) error }, bool) {
	if b.Decider == nil {
		return nil, false
	}
	if client, ok := b.Decider.(*bialy.Client); ok {
		// A missing checkpoint is provisioned by Warm; inference remains unavailable.
		if !client.Status().Warmable() {
			return nil, false
		}
	} else if !b.Decider.Available() {
		return nil, false
	}
	warmer, ok := b.Decider.(interface{ Warm(context.Context) error })
	return warmer, ok
}

// NeedsProvisioning distinguishes optional checkpoint download from installed-engine warming.
func (b *Runtime) NeedsProvisioning() bool {
	client, ok := b.Decider.(*bialy.Client)
	return ok && client.Status() == bialy.ReasonModelMissing
}

// Warm provisions missing weights and prepares the decision engine.
func (b *Runtime) Warm(ctx context.Context) error {
	warmer, ok := b.Warmer()
	if !ok {
		return nil
	}
	if client, ok := b.Decider.(*bialy.Client); ok {
		// Packaged apps bundle the checkpoint; a missing one is provisioned here.
		status := client.Status()
		if !status.Warmable() {
			return nil
		}
		if status == bialy.ReasonModelMissing {
			cfg := client.Config()
			slog.InfoContext(ctx, "decision checkpoint not installed; provisioning", "model", cfg.ModelID, "dir", cfg.ModelDir)
			if err := bialy.EnsureModel(ctx, cfg.ModelDir, nil); err != nil {
				if ctx.Err() == nil {
					slog.WarnContext(ctx, "decision checkpoint not provisioned; decisions abstain and ranking sites stay lexical", "error", err)
				}
				return nil
			}
		}
	}
	if err := warmer.Warm(ctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "decision engine did not warm", "error", err)
	}
	return nil
}
