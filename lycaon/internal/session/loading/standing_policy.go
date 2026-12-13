package loading

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProposeSpeculativeTools submits mid-turn speculative tool additions through
// the turnload ledger (Decision 003). Within a warm turn, additions are
// deferred until the next turn open or cold/failover boundary so the standing
// tool surface stays byte-identical mid-turn.
func (m *Service) ProposeSpeculativeTools(_ context.Context, sess *api.Session, proposed map[string]float64) (applied, deferred []string) {
	if m == nil || m.Ledger == nil || sess == nil || len(proposed) == 0 {
		return nil, nil
	}
	return m.Ledger.AddSpeculative(sess.ID, proposed)
}

// WithdrawTools immediately removes unavailable or policy-revoked tools from
// the session's standing and loadable sets so they are absent from the next
// dispatch and refused if invoked (Decision 003).
func (m *Service) WithdrawTools(_ context.Context, sess *api.Session, names []string, reason turnload.WithdrawalReason) []string {
	if m == nil || m.Ledger == nil || sess == nil || len(names) == 0 {
		return nil
	}
	return m.Ledger.Withdraw(sess.ID, names, reason)
}

// ReconcileStandingTools compares the session's active standing and deferred
// speculative tools against the live registry and current policy-permitted
// tool list, immediately withdrawing unavailable or policy-revoked tools.
func (m *Service) ReconcileStandingTools(
	_ context.Context,
	sess *api.Session,
	permitted []tools.ToolMeta,
	registry tools.ToolRegistry,
	openWorld bool,
) []string {
	if m == nil || m.Ledger == nil || sess == nil {
		return nil
	}
	active := m.Ledger.Active(sess.ID)
	deferred := m.Ledger.DeferredSpeculative(sess.ID)
	if len(active) == 0 && len(deferred) == 0 {
		return nil
	}
	candidates := make(map[string]bool, len(active)+len(deferred))
	for name := range active {
		candidates[name] = true
	}
	for _, name := range deferred {
		candidates[name] = true
	}
	permittedSet := make(map[string]bool, len(permitted))
	for _, meta := range permitted {
		if name := strings.TrimSpace(meta.Name); name != "" {
			permittedSet[name] = true
		}
	}
	var unavailable, revoked []string
	for name := range candidates {
		if registry != nil {
			if _, ok := registry.Definition(name); !ok {
				unavailable = append(unavailable, name)
				continue
			}
		}
		if !permittedSet[name] {
			// On closed coordinator surfaces, already-activated live non-catalog
			// tools remain addressable unless unregistered above.
			if !openWorld && !toolcontract.IsCatalog(name) {
				continue
			}
			revoked = append(revoked, name)
		}
	}
	var withdrawn []string
	if len(unavailable) > 0 {
		sort.Strings(unavailable)
		withdrawn = append(withdrawn, m.Ledger.Withdraw(sess.ID, unavailable, turnload.WithdrawalUnavailability)...)
	}
	if len(revoked) > 0 {
		sort.Strings(revoked)
		withdrawn = append(withdrawn, m.Ledger.Withdraw(sess.ID, revoked, turnload.WithdrawalPolicyRevocation)...)
	}
	sort.Strings(withdrawn)
	return withdrawn
}

// RecordModelFailover records a mid-turn provider or model failover on the
// turnload ledger, opening a cold boundary and promoting any still-loadable
// deferred speculative tools for subsequent sends (Decision 003).
func (m *Service) RecordModelFailover(_ context.Context, sess *api.Session, fromProvider, fromModel, toProvider, toModel string) []string {
	if m == nil || m.Ledger == nil || sess == nil {
		return nil
	}
	return m.Ledger.FailoverModel(sess.ID, fromProvider, fromModel, toProvider, toModel)
}
