package loading

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReconcileStandingTools checks standing grants against both live binding owners.
func (m *Service) ReconcileStandingTools(ctx context.Context, sess *api.Session, permitted []tools.ToolMeta, registry tools.ToolRegistry) {
	if m == nil || m.Ledger == nil || sess == nil {
		return
	}
	standing := m.Ledger.Standing(sess.ID)
	if len(standing.Tools) == 0 {
		return
	}
	ids := make(map[string]string, len(permitted))
	for _, meta := range permitted {
		if id, known := meta.BindingIdentity(); known {
			ids[strings.TrimSpace(meta.Name)] = id
		}
	}
	var unavailable, revoked []turnload.Load
	for _, load := range standing.Tools {
		if registry != nil {
			def, ok := registry.Definition(load.Tool)
			id, known := def.Meta.BindingIdentity()
			if !ok || !known || id != load.Identity {
				unavailable = append(unavailable, load)
				continue
			}
		}
		if id, ok := ids[load.Tool]; !ok || id != load.Identity {
			revoked = append(revoked, load)
		}
	}
	m.withdraw(ctx, sess, unavailable, turnload.WithdrawalUnavailability)
	m.withdraw(ctx, sess, revoked, turnload.WithdrawalPolicyRevocation)
}

func (m *Service) withdraw(ctx context.Context, sess *api.Session, stale []turnload.Load, reason turnload.WithdrawalReason) {
	if len(stale) == 0 {
		return
	}
	if removed := m.Ledger.Withdraw(sess.ID, stale); len(removed) > 0 {
		m.recordTurnLoad(ctx, sess, sess.ID, store.TurnLoadReceipt{
			Trigger:   store.TurnLoadTriggerVisibility,
			Reason:    string(reason),
			Abstained: true,
			Decisions: marshalJSON(map[string]any{"withdrawn": removed}),
		})
	}
}

// RecordModelFailover binds a route change to the current opening.
func (m *Service) RecordModelFailover(ctx context.Context, sess *api.Session, fromProvider, fromModel, toProvider, toModel string) {
	if m == nil || m.Ledger == nil || sess == nil {
		return
	}
	m.recordTurnLoad(ctx, sess, sess.ID, store.TurnLoadReceipt{
		Trigger:   store.TurnLoadTriggerVisibility,
		Reason:    string(turnload.ColdModelChanged),
		Abstained: true,
		Decisions: marshalJSON(map[string]string{
			"from_provider": fromProvider, "from_model": fromModel,
			"to_provider": toProvider, "to_model": toModel,
		}),
	})
}
