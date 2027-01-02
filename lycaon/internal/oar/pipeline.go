package oar

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// PipelineResult is the outcome of one GuardPipeline.Evaluate call.
type PipelineResult struct {
	// Decision is the resolved outcome ([OAR-EVAL-6]). Nil means none.
	Decision *Decision
	// Decisions holds every blocking decision when EvaluateBlockAll runs.
	Decisions []Decision
	Trace     AppliedRulesTrace
	// Enforced is false when EvaluateBlock runs for an Anchor that was not EnableAnchor'd.
	Enforced bool
	// AppliedOnFire is every on_fire action of a rule that fired and was
	// enforced, in evaluation order, including a rule whose effect lost
	// precedence ([OAR-EVAL-9]).
	AppliedOnFire []OnFireAction
	// PublishedEvents reports publish_event records accepted by the host stream.
	PublishedEvents []OnFireEvent
}

// RuleSetForFunc resolves the RuleSet for one evaluation. Nil or a nil return
// keeps the device RuleSet installed at pipeline construction.
type RuleSetForFunc func(ctx context.Context, sessionID string) *RuleSet

// GuardPipeline runs OAR rules at a lifecycle stage (or concrete anchor).
type GuardPipeline struct {
	rules           *RuleSet
	ruleSetFor      RuleSetForFunc
	counters        *CounterStore
	detectors       *DetectorRegistry
	publisher       EventPublisher
	enforcedAnchors map[string]bool // catalog Anchor ids for EvaluateBlock
	mcpBindingsFor  MCPBindingsForFunc
	mcpSchemaApply  MCPSchemaApplyFunc
	loader          *Loader
	factProviders   map[string]FactProvider
	advisorySink    AdvisorySink
}

// NewGuardPipeline wires the engine pieces into the runtime pipeline.
func NewGuardPipeline(rules *RuleSet, loader *Loader, counters *CounterStore) *GuardPipeline {
	if counters == nil {
		counters = NewCounterStore()
	}
	detectors := NewDetectorRegistry()
	if loader != nil {
		if reg := loader.Detectors(); reg != nil {
			detectors = reg
		}
	}
	return &GuardPipeline{
		rules:     rules,
		counters:  counters,
		detectors: detectors,
		publisher: unavailablePublisher{},
		loader:    loader,
	}
}

// SetDetectors replaces the detector registry.
func (p *GuardPipeline) SetDetectors(r *DetectorRegistry) {
	if p == nil {
		return
	}
	if r == nil {
		r = NewDetectorRegistry()
	}
	p.detectors = r
}

// SetEventPublisher installs the on_fire event sink.
func (p *GuardPipeline) SetEventPublisher(publisher EventPublisher) {
	if p == nil {
		return
	}
	if publisher == nil {
		publisher = unavailablePublisher{}
	}
	p.publisher = publisher
}

// Counters returns the engine counter store (tests / host sync).
func (p *GuardPipeline) Counters() *CounterStore {
	if p == nil {
		return nil
	}
	return p.counters
}

// Rules returns the device RuleSet installed at construction.
func (p *GuardPipeline) Rules() *RuleSet {
	if p == nil {
		return nil
	}
	return p.rules
}

// SetRuleSetFor installs a per-evaluation RuleSet resolver. Nil clears it.
func (p *GuardPipeline) SetRuleSetFor(fn RuleSetForFunc) {
	if p == nil {
		return
	}
	p.ruleSetFor = fn
}

func (p *GuardPipeline) effectiveRules(ctx context.Context, sessionID string) *RuleSet {
	if p == nil {
		return nil
	}
	if p.ruleSetFor != nil {
		if rs := p.ruleSetFor(ctx, sessionID); rs != nil {
			return rs
		}
	}
	return p.rules
}

// Evaluate runs rules for stage against gc. Ordering is kind then id.
func (p *GuardPipeline) Evaluate(ctx context.Context, stage Stage, gc *GuardContext) (*PipelineResult, error) {
	res := &PipelineResult{Enforced: true}
	if p == nil {
		return res, nil
	}
	if gc == nil {
		gc = NewGuardContext()
	}
	unlock := p.counters.beginOccurrence(gc.Session.SessionID)
	defer unlock()
	rules := p.effectiveRules(ctx, gc.Session.SessionID)
	if rules == nil {
		return res, nil
	}
	p.registerFactProviders(gc)
	p.observeActivity(gc)
	gc.DeriveToolClassFacts()
	decl := p.declaration()
	holder := newEvalHolderWithDecl(gc, rules, p.counters, decl)
	publishOccurrenceAnchor(gc, "", decl)
	p.counters.applyRunCounts(gc, string(stage))

	matched, selectionErrors := p.selectRules(holder, rules, stage, "", gc)
	if err := p.evaluateMatched(ctx, holder, gc, matched, selectionErrors, stage, res); err != nil {
		return res, err
	}
	p.counters.recordOccurrence(gc, string(stage), res.Decision)
	return res, nil
}

// evaluateMatched evaluates selected rules and resolves one Decision.
func (p *GuardPipeline) evaluateMatched(ctx context.Context, holder *evalHolder, gc *GuardContext, matched []*Rule, selectionErrors map[*Rule]error, stage Stage, res *PipelineResult) error {
	return p.evaluateMatchedMode(ctx, holder, gc, matched, selectionErrors, stage, res, false)
}

func (p *GuardPipeline) evaluateMatchedMode(ctx context.Context, holder *evalHolder, gc *GuardContext, matched []*Rule, selectionErrors map[*Rule]error, stage Stage, res *PipelineResult, collectAllBlocks bool) error {
	var blocks, nudges, warns []Decision
	for _, r := range matched {
		detectorState := captureDetectorFacts(gc)
		restoreRuleDetector := func() {
			if r.Kind == KindDetector {
				restoreDetectorFacts(gc, detectorState)
			}
		}
		reader := holder
		if r.Kind == KindDetector {
			reader = holder.apart()
		}
		outcome, err := TraceErrored, selectionErrors[r]
		if err == nil {
			outcome, err = p.evalRule(ctx, reader, r, gc)
		}
		if err != nil {
			restoreRuleDetector()
			// [OAR-OPS-1] A monitor rule that raises is recorded; its on_error
			// is not applied.
			if r.Enforcement == "monitor" {
				res.Trace.Add(TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: TraceMonitoredErrored, Error: err.Error()})
				continue
			}
			res.Trace.Add(TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: TraceErrored, Error: err.Error()})
			d, stop, applyErr := p.applyOnError(ctx, r, gc, err)
			if applyErr != nil {
				return applyErr
			}
			if d != nil {
				blocks = append(blocks, *d)
				if stop {
					res.Decision = resolve(blocks, nil, nil)
					return nil
				}
			}
			continue
		}
		if observedOnly(outcome) {
			res.Trace.Add(TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: outcome, Effect: r.Effect})
			restoreRuleDetector()
			continue
		}
		d, decErr := decisionFromRule(ctx, reader, r, gc, nil)
		restoreRuleDetector()
		if decErr != nil {
			if r.Enforcement == "monitor" {
				res.Trace.Add(TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: TraceMonitoredErrored, Error: decErr.Error()})
				continue
			}
			res.Trace.Add(TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: TraceErrored, Error: decErr.Error()})
			errDec, stop, applyErr := p.applyOnError(ctx, r, gc, decErr)
			if applyErr != nil {
				return applyErr
			}
			if errDec != nil {
				blocks = append(blocks, *errDec)
				if stop {
					res.Decision = resolve(blocks, nil, nil)
					return nil
				}
			}
			continue
		}
		fired := TraceEntry{Rule: r.Qualified(), Stage: stage, Outcome: outcome, Effect: r.Effect}
		if d.NextStepsErr != nil {
			fired.Error = d.NextStepsErr.Error()
		}
		res.Trace.Add(fired)
		event := OnFireEvent{
			SessionID: gc.Session.SessionID,
			Rule:      r.Qualified(),
			Anchor:    r.Anchor,
			Effect:    r.Effect,
		}
		// Rules read the counter snapshot taken before this occurrence, so
		// applying side-effects here cannot change what a later rule reads
		// ([OAR-FIRE-5]). An event the host cannot accept never changes the
		// decision, the trace, or a counter ([OAR-FIRE-7]).
		applied := ExecuteOnFire(ctx, p.counters, p.publisher, event, counterKeyFor(r, gc), r.OnFire)
		res.AppliedOnFire = append(res.AppliedOnFire, applied...)
		for _, action := range applied {
			if action == OnFirePublishEvent {
				res.PublishedEvents = append(res.PublishedEvents, event)
			}
		}
		switch r.Effect {
		case oarcore.EffectBlock:
			if collectAllBlocks {
				blocks = append(blocks, d)
				continue
			}
			// [OAR-EVAL-3] the first enforced block short-circuits.
			res.Decision = resolve([]Decision{d}, nil, nil)
			return nil
		case oarcore.EffectNudge:
			nudges = append(nudges, d)
		case oarcore.EffectWarn:
			warns = append(warns, d)
		case oarcore.EffectAllow:
		}
	}
	if collectAllBlocks && len(blocks) > 0 {
		res.Decisions = blocks
	}
	res.Decision = resolve(blocks, nudges, warns)
	return nil
}

func (p *GuardPipeline) selectRules(holder *evalHolder, rules *RuleSet, stage Stage, anchor string, gc *GuardContext) ([]*Rule, map[*Rule]error) {
	var out []*Rule
	errs := map[*Rule]error{}
	var src []*Rule
	if rules == nil {
		return nil, errs
	}
	if anchor != "" {
		src = rules.OnAnchor(anchor)
	} else {
		src = rules.All()
	}
	for _, r := range src {
		if enforcementOff(r) {
			continue
		}
		if StageFromAnchor(r.Anchor) != stage {
			continue
		}
		matches, err := holder.matchesSelector(r, gc)
		if err != nil {
			out = append(out, r)
			errs[r] = err
			continue
		}
		if !matches {
			continue
		}
		out = append(out, r)
	}
	return out, errs
}

// evalRule reports the trace outcome. Fired is TraceFired or TraceMonitoredFired.
func (p *GuardPipeline) evalRule(ctx context.Context, holder *evalHolder, r *Rule, gc *GuardContext) (outcome TraceOutcome, err error) {
	// Flow precedes the potentially raising condition ([OAR-EVAL-2]).
	if len(r.Flow) > 0 && !FlowMatches(gc.Session.RecentToolNames, r.Flow) {
		return notFiredOutcome(r), nil
	}
	if err := p.maybeApplyMCPSchema(ctx, r.Anchor, []*Rule{r}, gc); err != nil {
		return TraceErrored, err
	}
	names := RuleFactsReferenced(r)
	if r.Kind == KindDetector {
		names = withoutDetectorFacts(names)
	}
	if err := AssembleFacts(gc, names); err != nil {
		return TraceErrored, err
	}
	if holder != nil {
		holder.setCurrentRule(r)
	}
	key := counterKeyFor(r, gc)
	gc.Counters.FireCount = holder.getCounter(gc.Session.SessionID, key, CounterFire)
	gc.Counters.BreakerCount = holder.getCounter(gc.Session.SessionID, key, CounterBreaker)
	if r.Kind == KindDetector {
		ref := ""
		if r.Detector != nil {
			ref = r.Detector.Ref
		}
		findings, derr := p.detectors.Dispatch(ref, gc)
		if derr != nil {
			return TraceErrored, derr
		}
		// Observation facts only — rule when defines thresholds / fire decision.
		if err := ApplyFindings(gc, findings); err != nil {
			return TraceErrored, err
		}
	}
	ok, err := evalRuleWhen(ctx, holder, r, gc)
	if err != nil {
		return TraceErrored, err
	}
	if !ok {
		return notFiredOutcome(r), nil
	}
	if r.document != nil {
		act, actErr := holder.activationFor(gc)
		if actErr != nil {
			return TraceErrored, actErr
		}
		if _, err := r.document.RenderCopy(act); err != nil {
			return TraceErrored, err
		}
	}
	if r.Enforcement == "monitor" {
		return TraceMonitoredFired, nil
	}
	return TraceFired, nil
}

// enforcementOff reports a rule operator configuration disabled: it is not
// selected, evaluated, or traced, and stays loaded so a load-time error in it
// is still reported.
func enforcementOff(r *Rule) bool { return r.Disabled }

// notFiredOutcome distinguishes a monitor rule that would not have fired from an
// enforcing one that did not ([OAR-OPS-7]).
func notFiredOutcome(r *Rule) TraceOutcome {
	if r.Enforcement == "monitor" {
		return TraceMonitoredPassed
	}
	return TracePassed
}

// observedOnly reports outcomes that contribute no decision and no side-effect:
// a rule that did not fire, and any monitor-mode rule ([OAR-OPS-1]).
func observedOnly(o TraceOutcome) bool {
	return o == TracePassed || o == TraceMonitoredPassed || o == TraceMonitoredFired
}

func (p *GuardPipeline) applyOnError(ctx context.Context, r *Rule, gc *GuardContext, evalErr error) (d *Decision, stop bool, err error) {
	// [OAR-OPS-1] A monitor rule's on_error is never applied.
	if r.Enforcement == "monitor" {
		return nil, false, nil
	}
	switch r.OnError {
	case "fail_open":
		return nil, false, nil
	case "fail_closed", "":
		// [OAR-OPS-2] fired block.
		data := map[string]any{"error": evalErr.Error()}
		dec := errorBlockDecision(r, gc, data)
		dec.Effect = oarcore.EffectBlock
		return &dec, true, nil
	default:
		// [OAR-OPS-4] block under the substitute rule's identifier and copy; the
		// rule-set check guarantees the substitute is loaded.
		data := map[string]any{"error": evalErr.Error()}
		if r.errorTarget == nil {
			return nil, false, fmt.Errorf("[OAR-OPS-4] rule %s on_error names %s, which is not loaded", r.Qualified(), r.OnError)
		}
		dec := errorBlockDecision(r.errorTarget, gc, data)
		dec.Effect = oarcore.EffectBlock
		dec.OnFire = nil
		return &dec, true, nil
	}
}

// SetFactProvider binds a lazily produced host observation to its declared fact.
func (p *GuardPipeline) SetFactProvider(name string, provider FactProvider) {
	requireDeclaredProvider(name)
	if p.factProviders == nil {
		p.factProviders = map[string]FactProvider{}
	}
	p.factProviders[name] = provider
}

func (p *GuardPipeline) registerFactProviders(gc *GuardContext) {
	for name, provider := range p.factProviders {
		if _, supplied := gc.lazy.providers[name]; !supplied {
			gc.RegisterProvider(name, provider)
		}
	}
}

// withoutDetectorFacts drops the facts a detector rule's own detector publishes,
// so assembly never runs their providers before the detector does.
func withoutDetectorFacts(names []string) []string {
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if !isDetectorFact(name) {
			kept = append(kept, name)
		}
	}
	return kept
}
