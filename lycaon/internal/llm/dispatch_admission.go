package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

// callAdmission carries call-scoped capacity policy into the decorated provider chain
// so preparation and secret screening run outside inference capacity.
type callAdmission struct {
	plane        *UtilityPlane
	capacityKey  string
	singleFlight bool
	foreground   bool
	class        UtilityClass
	preemptable  bool

	// dispatched reports that this admitted call crossed the handoff after its
	// outbound secret screen. It is set in dispatchContext and nowhere else,
	// once per call even when inner retry layers make several provider attempts.
	dispatched atomic.Bool
	preempted  atomic.Bool
}

type admittedProvider interface {
	completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error)
	streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error)
}

func completeWithAdmission(ctx context.Context, p modelcall.Provider, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	if ap, ok := p.(admittedProvider); ok {
		return ap.completeAdmitted(ctx, req, adm)
	}
	return p.Complete(ctx, req)
}

func streamWithAdmission(ctx context.Context, p modelcall.Provider, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	if ap, ok := p.(admittedProvider); ok {
		return ap.streamAdmitted(ctx, req, adm)
	}
	return p.Stream(ctx, req)
}

func (a *callAdmission) markDispatched() {
	if a != nil {
		a.dispatched.Store(true)
	}
}

func (a *callAdmission) Dispatched() bool {
	return a != nil && a.dispatched.Load()
}

func (a *callAdmission) PreemptErr() error {
	if a != nil && a.preempted.Load() {
		return context.Canceled
	}
	return nil
}

type secretScreenedProvider struct {
	inner              modelcall.Provider
	destination        ScreenDestination
	resolveDestination func() ScreenDestination
	screen             OutboundSecretScreen
	registry           *Registry
	capacityKey        string
	limit              int
	capacity           *modelcall.CapacityGroup
}

func (p *secretScreenedProvider) ID() string                              { return p.inner.ID() }
func (p *secretScreenedProvider) Models() []modelcall.ModelInfo           { return p.inner.Models() }
func (p *secretScreenedProvider) Profile() providerprofile.Profile        { return p.inner.Profile() }
func (p *secretScreenedProvider) generationLimit() int                    { return p.limit }
func (p *secretScreenedProvider) CapacityGroup() *modelcall.CapacityGroup { return p.capacity }

func (p *secretScreenedProvider) defaultForegroundAdmission() *callAdmission {
	if p.registry == nil {
		return nil
	}
	plane := p.registry.utilityPlane.Load()
	if plane == nil || !plane.limited(p) {
		return nil
	}
	key := p.capacityKey
	if key == "" {
		key = modelcall.CapacityKey(p)
	}
	return &callAdmission{
		plane:        plane,
		capacityKey:  key,
		singleFlight: true,
		foreground:   true,
	}
}

func (p *secretScreenedProvider) currentDestination() ScreenDestination {
	if p.resolveDestination != nil {
		return p.resolveDestination()
	}
	return p.destination
}

func (p *secretScreenedProvider) currentPolicyRevision(ctx context.Context, projectDir string) (string, bool) {
	if overrides, frozen := thinkingPolicyFromContext(ctx); frozen {
		sum := sha256SumJSON(overrides)
		return "frozen:" + hex.EncodeToString(sum[:8]), true
	}
	if p.registry == nil {
		return "", true
	}
	store := p.registry.thinkingPolicy.Load()
	if store == nil {
		return "", true
	}
	policy, err := store.Get(SettingsScopeProject, projectDir)
	if err != nil {
		return "", false
	}
	sum := sha256SumJSON(policy.ThinkingOverrides)
	return "store:" + hex.EncodeToString(sum[:8]), true
}

func (p *secretScreenedProvider) screenOnce(ctx context.Context, baseReq modelcall.CompletionRequest, reprepared bool) (modelcall.CompletionRequest, screenBasis, error) {
	started := time.Now()
	ctx, span := observability.BeginBlockingPhase(ctx, observability.PhaseOutboundScreen, observability.PhaseOwner{}, nil, "reprepared", reprepared)
	dest := p.currentDestination()
	prepared := baseReq
	if reprepared && p.registry != nil {
		var err error
		prepared, err = (&thinkingPolicyProvider{Provider: p.inner, registry: p.registry}).prepare(ctx, cloneCompletionRequest(baseReq), nil)
		if err != nil {
			span.End(err)
			lifecycleFromContext(ctx).record(ctx, "screened", "screen_ms", time.Since(started).Milliseconds(), "failed", true)
			return modelcall.CompletionRequest{}, screenBasis{}, err
		}
	}
	policyRev, ok := p.currentPolicyRevision(ctx, prepared.Debug.ProjectDir)
	if !ok {
		policyRev = "invalid"
	}
	var screened modelcall.CompletionRequest
	var basis screenBasis
	var err error
	if revScreen, ok := p.screen.(revalidatingSecretScreen); ok {
		screened, basis, err = revScreen.ScreenWithBasis(ctx, dest, policyRev, prepared)
	} else {
		screened, err = p.screen.Screen(ctx, dest, prepared)
	}
	if err == nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	span.End(err)
	lifecycleFromContext(ctx).record(ctx, "screened", "screen_ms", time.Since(started).Milliseconds(), "failed", err != nil)
	return screened, basis, err
}

// screenedDispatchLease releases a scarce UtilityPlane lane during retry
// backoff and reacquires admission + screening freshness before the next send.
type screenedDispatchLease struct {
	provider      *secretScreenedProvider
	original      modelcall.CompletionRequest
	adm           *callAdmission
	rawCancel     context.CancelFunc
	preemptCancel context.CancelFunc

	mu          sync.Mutex
	screened    modelcall.CompletionRequest
	basis       screenBasis
	laneRelease func()
}

func (l *screenedDispatchLease) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	rel := l.laneRelease
	l.laneRelease = nil
	cancel := l.rawCancel
	l.rawCancel = nil
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if rel != nil {
		rel()
	}
}

func (l *screenedDispatchLease) ReleaseForWait() {
	if l == nil {
		return
	}
	l.mu.Lock()
	rel := l.laneRelease
	l.laneRelease = nil
	l.mu.Unlock()
	if rel != nil {
		rel()
	}
}

func (l *screenedDispatchLease) ReacquireAfterWait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	screened := l.screened
	basis := l.basis
	l.mu.Unlock()

	checkFresh := func(allowWait bool) BasisFreshness {
		revScreen, ok := l.provider.screen.(revalidatingSecretScreen)
		if !ok {
			return BasisChanged
		}
		dest := l.provider.currentDestination()
		policyRev, revOK := l.provider.currentPolicyRevision(ctx, l.original.Debug.ProjectDir)
		if !revOK {
			return BasisChanged
		}
		return revScreen.FreshBasis(ctx, dest, policyRev, l.original, basis, allowWait)
	}
	rescreened := false
	rescreen := func() error {
		nextScreened, nextBasis, err := l.provider.screenOnce(ctx, l.original, true)
		if err != nil {
			return err
		}
		screened = nextScreened
		basis = nextBasis
		rescreened = true
		return nil
	}

	var release func()
	if l.adm != nil && l.adm.plane != nil && l.adm.plane.lanes != nil && l.adm.singleFlight && l.adm.capacityKey != "" {
		waitCtx := ctx
		var cancelOverlay context.CancelFunc
		if !l.adm.foreground && l.adm.class == UtilityClassOverlay {
			waitCtx, cancelOverlay = context.WithTimeout(ctx, l.adm.plane.lanes.overlayWaitOrDefault())
			defer cancelOverlay()
		}
		laneRel, _, didRescreen, admitErr := l.adm.plane.lanes.admitWithRevalidate(
			waitCtx,
			l.adm.capacityKey,
			l.adm.singleFlight,
			laneRequest{foreground: l.adm.foreground, preempt: l.preemptCancel, waitForIdle: l.adm.preemptable && l.adm.class != UtilityClassOverlay},
			checkFresh,
			rescreen,
		)
		if admitErr != nil {
			if ctx.Err() == nil && !l.adm.foreground && l.adm.class == UtilityClassOverlay && waitCtx.Err() != nil {
				admitErr = ErrLiteBusy
			}
			return admitErr
		}
		if didRescreen {
			rescreened = true
		}
		release = laneRel
	} else if checkFresh(true) != BasisUnchanged {
		// Uncontended / hosted providers still verify screening freshness before re-sending.
		if err := rescreen(); err != nil {
			return err
		}
	}

	l.mu.Lock()
	changed := rescreened && sha256SumJSON(screened.Messages) != sha256SumJSON(l.screened.Messages)
	l.screened = screened
	l.basis = basis
	l.laneRelease = release
	l.mu.Unlock()

	if changed {
		return providerretry.ErrScreenBasisUpdated
	}
	return nil
}

func (l *screenedDispatchLease) currentScreened() modelcall.CompletionRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.screened
}

func (p *secretScreenedProvider) screenAndAdmit(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (context.Context, *screenedDispatchLease, *callAdmission, error) {
	original := cloneCompletionRequest(req)
	budget := providerretry.RequestDeliveryBudget(ctx, nil)
	wasAnchored := budget.IsAnchored()
	screenStart := budget.Now()
	screened, basis, err := p.screenOnce(ctx, original, false)
	if err != nil {
		return nil, nil, nil, err
	}
	screenEnd := budget.Now()
	if wasAnchored {
		// Retain any elapsed pre-screening cooldown time while excluding exempt approval wait.
		budget.ExtendForExemptApproval(screenEnd.Sub(screenStart))
	} else {
		// Anchor the capacity window once upon entering provider admission after screening/approval.
		budget.Anchor(screenEnd)
	}
	if adm == nil {
		adm = p.defaultForegroundAdmission()
	}
	lease := &screenedDispatchLease{
		provider: p,
		original: original,
		adm:      adm,
		screened: screened,
		basis:    basis,
	}
	if adm == nil || adm.plane == nil || adm.plane.lanes == nil || !adm.singleFlight || adm.capacityKey == "" {
		return providerretry.WithDispatchLease(ctx, lease), lease, adm, nil
	}

	waitCtx := ctx
	var cancelOverlay context.CancelFunc
	if !adm.foreground && adm.class == UtilityClassOverlay {
		waitCtx, cancelOverlay = context.WithTimeout(ctx, adm.plane.lanes.overlayWaitOrDefault())
		defer cancelOverlay()
	}
	var cancelCapacityWait context.CancelFunc
	capNow := budget.Now()
	if capDeadline, hasCapDeadline := budget.EffectiveCapacityDeadline(ctx, 0, capNow); hasCapDeadline {
		remaining := capDeadline.Sub(capNow)
		if remaining <= 0 {
			return nil, nil, nil, &failure.ProviderOverloadedError{
				ProviderID: p.ID(),
				Model:      original.Model,
				Status:     http.StatusServiceUnavailable,
				Attempts:   budget.Attempts(),
				Detail:     "provider capacity window expired before dispatch admission",
			}
		}
		waitCtx, cancelCapacityWait = context.WithDeadlineCause(waitCtx, time.Now().Add(remaining), providerretry.ErrCapacityWindowExpired)
		defer cancelCapacityWait()
	}

	admittedCtx := ctx
	var rawCancel context.CancelFunc
	var preemptCancel context.CancelFunc
	if !adm.foreground && adm.preemptable {
		admittedCtx, rawCancel = context.WithCancel(ctx)
		preemptCancel = func() {
			if ctx.Err() == nil {
				adm.preempted.Store(true)
			}
			rawCancel()
		}
	}

	checkFresh := func(allowWait bool) BasisFreshness {
		revScreen, ok := p.screen.(revalidatingSecretScreen)
		if !ok {
			return BasisChanged
		}
		dest := p.currentDestination()
		policyRev, revOK := p.currentPolicyRevision(ctx, original.Debug.ProjectDir)
		if !revOK {
			return BasisChanged
		}
		return revScreen.FreshBasis(ctx, dest, policyRev, original, basis, allowWait)
	}
	rescreen := func() error {
		var rescreenErr error
		screened, basis, rescreenErr = p.screenOnce(ctx, original, true)
		return rescreenErr
	}

	queueStart := time.Now()
	admitCtx, admitSpan := observability.BeginBlockingPhase(waitCtx, observability.PhaseDispatchAdmission, observability.PhaseOwner{}, nil, "foreground", adm.foreground)
	release, waited, rescreened, admitErr := adm.plane.lanes.admitWithRevalidate(
		admitCtx, adm.capacityKey, adm.singleFlight, laneRequest{foreground: adm.foreground, preempt: preemptCancel, waitForIdle: adm.preemptable && adm.class != UtilityClassOverlay}, checkFresh, rescreen,
	)
	admitSpan.End(admitErr, "contended", waited, "rescreened", rescreened)
	if admitErr != nil {
		if rawCancel != nil {
			rawCancel()
		}
		if ctx.Err() == nil && errors.Is(context.Cause(waitCtx), providerretry.ErrCapacityWindowExpired) {
			admitErr = &failure.ProviderOverloadedError{
				ProviderID: p.ID(),
				Model:      original.Model,
				Status:     http.StatusServiceUnavailable,
				Attempts:   budget.Attempts(),
				Detail:     "provider capacity window expired waiting for dispatch admission",
			}
		} else if ctx.Err() == nil && !adm.foreground && adm.class == UtilityClassOverlay && waitCtx.Err() != nil {
			admitErr = ErrLiteBusy
		}
		lifecycleFromContext(ctx).record(ctx, "admitted",
			"queue_ms", time.Since(queueStart).Milliseconds(), "contended", waited, "rescreened", rescreened, "failed", true)
		return nil, nil, nil, admitErr
	}
	lifecycleFromContext(ctx).record(ctx, "admitted",
		"queue_ms", time.Since(queueStart).Milliseconds(), "contended", waited, "rescreened", rescreened, "failed", false)
	lease.screened = screened
	lease.basis = basis
	lease.rawCancel = rawCancel
	lease.preemptCancel = preemptCancel
	lease.laneRelease = release
	if err := admittedCtx.Err(); err != nil {
		lease.Release()
		return nil, nil, nil, context.Cause(admittedCtx)
	}
	return providerretry.WithDispatchLease(admittedCtx, lease), lease, adm, nil
}

func (p *secretScreenedProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeAdmitted(ctx, req, nil)
}

func (p *secretScreenedProvider) completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	admittedCtx, lease, effective, err := p.screenAndAdmit(ctx, req, adm)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	for {
		comp, err := completeWithAdmission(admittedCtx, p.inner, lease.currentScreened(), effective)
		if errors.Is(err, providerretry.ErrScreenBasisUpdated) {
			continue
		}
		return comp, err
	}
}

func (p *secretScreenedProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return p.streamAdmitted(ctx, req, nil)
}

func (p *secretScreenedProvider) streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	admittedCtx, lease, effective, err := p.screenAndAdmit(ctx, req, adm)
	if err != nil {
		return nil, err
	}
	for {
		ch, err := streamWithAdmission(admittedCtx, p.inner, lease.currentScreened(), effective)
		if errors.Is(err, providerretry.ErrScreenBasisUpdated) {
			continue
		}
		if err != nil {
			lease.Release()
			return nil, err
		}
		return releaseAfterStream(ctx, ch, lease.Release), nil
	}
}

func cloneCompletionRequest(req modelcall.CompletionRequest) modelcall.CompletionRequest {
	out := req
	if len(req.Messages) > 0 {
		out.Messages = append([]api.Message(nil), req.Messages...)
	}
	if req.ThinkingOverride != nil {
		v := *req.ThinkingOverride
		out.ThinkingOverride = &v
	}
	out.Debug.ProjectID = strings.TrimSpace(out.Debug.ProjectID)
	return out
}

func sha256SumJSON(v any) [32]byte {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 {
		return [32]byte{}
	}
	return sha256.Sum256(raw)
}
