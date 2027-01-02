package confine

import (
	"context"
	"net/netip"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/workscope"
)

// The host installs what decides about egress: who is asked about a
// destination, the authored rules, and which local listeners a chat owns.

type egressResolverRegistration struct {
	fn   EgressResolver
	work workscope.Group
}

// SetEgressResolver installs the approval hook and returns its owner's drain.
// A nil hook clears the current resolver.
func SetEgressResolver(fn EgressResolver) func(context.Context) error {
	registration := &egressResolverRegistration{fn: fn}
	egressBroker.mu.Lock()
	egressBroker.resolverOwner = registration
	egressBroker.resolver = nil
	if fn != nil {
		egressBroker.resolver = registration.resolve
	}
	egressBroker.mu.Unlock()
	return func(ctx context.Context) error {
		egressBroker.mu.Lock()
		if egressBroker.resolverOwner == registration {
			egressBroker.resolverOwner = nil
			egressBroker.resolver = nil
		}
		egressBroker.mu.Unlock()
		registration.work.Stop()
		if err := registration.work.Wait(ctx); err != nil {
			return err
		}
		egressBroker.mu.Lock()
		registration.fn = nil
		egressBroker.mu.Unlock()
		return nil
	}
}

func (r *egressResolverRegistration) resolve(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint, detection *EgressDetectionCitation) bool {
	egressBroker.mu.Lock()
	fn := r.fn
	if fn == nil {
		egressBroker.mu.Unlock()
		return false
	}
	ctx, finish, err := r.work.Begin(ctx)
	egressBroker.mu.Unlock()
	if err != nil {
		return false
	}
	defer finish()
	allow := fn(ctx, cmd, ep, detection)
	return allow && ctx.Err() == nil
}

// EgressRuleEffect is the authored policy result for one host. Reusable authority
// is evaluated separately by the approval gate.
type EgressRuleEffect string

const (
	EgressRuleDeny EgressRuleEffect = "deny"
	EgressRuleAsk  EgressRuleEffect = "ask"
)

// EgressRuleResult retains the authored pattern for citations.
type EgressRuleResult struct {
	Effect  EgressRuleEffect
	Pattern string
	UnitID  string
	PackID  string
	Scope   string
}

type egressRuleRegistration struct {
	fn func(context.Context, EgressCommand, string) EgressRuleResult
}

var ruleEvalMu sync.RWMutex
var activeRuleEval *egressRuleRegistration

// SetEgressRuleEvaluator installs the host policy until its owner releases it.
func SetEgressRuleEvaluator(fn func(context.Context, EgressCommand, string) EgressRuleResult) func() {
	registration := &egressRuleRegistration{fn: fn}
	ruleEvalMu.Lock()
	activeRuleEval = registration
	ruleEvalMu.Unlock()
	return func() {
		ruleEvalMu.Lock()
		defer ruleEvalMu.Unlock()
		if activeRuleEval == registration {
			activeRuleEval = nil
		}
		registration.fn = nil
	}
}

func currentRuleEval() func(context.Context, EgressCommand, string) EgressRuleResult {
	ruleEvalMu.RLock()
	defer ruleEvalMu.RUnlock()
	if activeRuleEval == nil {
		return nil
	}
	return activeRuleEval.fn
}

// OwnedLoopbackResolver observes an exact listener under current session and
// network policy. Its opaque resource identity is not a grant or cached lease.
type OwnedLoopbackResolver func(context.Context, EgressCommand, netip.AddrPort) (string, bool)

type ownedLoopbackRegistration struct {
	observe OwnedLoopbackResolver
	work    workscope.Group
}

// SetOwnedLoopbackResolver installs the observation boundary and returns its
// conditional shutdown. Releasing an older registration cannot remove a newer one.
func SetOwnedLoopbackResolver(resolver OwnedLoopbackResolver) func(context.Context) error {
	registration := &ownedLoopbackRegistration{observe: resolver}
	egressBroker.mu.Lock()
	egressBroker.ownedLoopback = registration
	egressBroker.mu.Unlock()
	return func(ctx context.Context) error {
		egressBroker.mu.Lock()
		if egressBroker.ownedLoopback == registration {
			egressBroker.ownedLoopback = nil
		}
		egressBroker.mu.Unlock()
		registration.work.Stop()
		return registration.work.Wait(ctx)
	}
}

func (r *ownedLoopbackRegistration) resolve(ctx context.Context, command EgressCommand, endpoint netip.AddrPort) (string, bool) {
	if r == nil || r.observe == nil {
		return "", false
	}
	admitted, finish, err := r.work.Begin(ctx)
	if err != nil {
		return "", false
	}
	defer finish()
	id, ok := r.observe(admitted, command, endpoint)
	return id, ok && id != "" && admitted.Err() == nil
}

func (b *egressBrokerT) ownedLoopbackFor(ctx context.Context, lineage string, endpoint netip.AddrPort) (string, bool) {
	if !endpoint.IsValid() || !endpoint.Addr().Unmap().IsLoopback() {
		return "", false
	}
	b.mu.Lock()
	command, live := b.tokens[lineage]
	observe := b.ownedLoopback
	b.mu.Unlock()
	if !live || observe == nil || command.SessionID == "" || !slices.Contains(command.OwnedLoopbackPorts, endpoint.Port()) || ctx.Err() != nil {
		return "", false
	}
	return observe.resolve(ctx, command, netip.AddrPortFrom(endpoint.Addr().Unmap(), endpoint.Port()))
}

func (b *egressBrokerT) reportLoopbackOwnershipRefusal(_ context.Context, lineage string, endpoint egressproxy.Endpoint) {
	// Retain the earlier allowed/connected observation: refusing later payload
	// does not undo bytes already delivered through the same connection.
	endpoint.Attempt = b.observeEndpoint(lineage, endpoint, false, nil)
	b.mu.Lock()
	defer b.mu.Unlock()
	if observed := b.repliedLocked(lineage, endpoint, false); observed != nil {
		observed.Outcome = "authority_refused"
	}
}
