package hoststate

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

type templateRecorderKey struct{}

func scopedTemplateRecorder(ctx context.Context) *pongoplain.BranchRecorder {
	recorder, _ := ctx.Value(templateRecorderKey{}).(*pongoplain.BranchRecorder)
	return recorder
}

type ruleRecorderKey struct{}
type nextStepObserverKey struct{}

func scopedRuleRecorder(ctx context.Context) *oar.RuleBranchRecorder {
	recorder, _ := ctx.Value(ruleRecorderKey{}).(*oar.RuleBranchRecorder)
	return recorder
}

func scopedNextStepObserver(ctx context.Context) oar.NextStepObserver {
	observer, _ := ctx.Value(nextStepObserverKey{}).(oar.NextStepObserver)
	return observer
}

// RuleRecordingContext records only the OAR evaluations reached from ctx.
func (t *CoverageTracker) RuleRecordingContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, ruleRecorderKey{}, t.ruleRec)
}

// ScopeRuleRecording isolates the occurrence when its caller has installed a dispatcher.
func (t *CoverageTracker) ScopeRuleRecording(ctx context.Context) (context.Context, func()) {
	if scopedRuleRecorder(ctx) != nil {
		return t.RuleRecordingContext(ctx), func() {}
	}
	return ctx, t.Install()
}

// WithScopedNextStepObserver attaches an observer to an existing rule recording.
func WithScopedNextStepObserver(ctx context.Context, observer oar.NextStepObserver) (context.Context, bool) {
	if scopedRuleRecorder(ctx) == nil {
		return ctx, false
	}
	return context.WithValue(ctx, nextStepObserverKey{}, observer), true
}

// TemplateRecordingContext records only the template renders reached from ctx.
func (t *CoverageTracker) TemplateRecordingContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, templateRecorderKey{}, t.templateRec)
}

// ScopeTemplateRecording isolates the render when its caller has installed a dispatcher.
func (t *CoverageTracker) ScopeTemplateRecording(ctx context.Context) (context.Context, func()) {
	if scopedTemplateRecorder(ctx) != nil {
		return t.TemplateRecordingContext(ctx), func() {}
	}
	return ctx, t.Install()
}

// ForkTemplateRecording captures one render sequence with the current case
// label and without installing a process-wide recorder.
func (t *CoverageTracker) ForkTemplateRecording(ctx context.Context) (context.Context, *CoverageTracker) {
	fork := t.Fork()
	fork.currentCase.Store(t.currentCase.Load())
	ctx = fork.TemplateRecordingContext(ctx)
	return ctx, fork
}

// MergeTemplateRecording joins a completed fork in original render order.
// The fork belongs to this merge after all its renders have finished.
func (t *CoverageTracker) MergeTemplateRecording(fork *CoverageTracker) {
	dst, src := t.templateRec, fork.templateRec
	dst.Mu.Lock()
	defer dst.Mu.Unlock()
	if dst.Rendered == nil {
		dst.Rendered = make(map[string]int, len(src.Rendered))
	}
	for ref, count := range src.Rendered {
		dst.Rendered[ref] += count
	}
	for id, hit := range src.Hits {
		out := dst.Hits[id]
		if out == nil {
			dst.Hits[id] = hit
			continue
		}
		out.TakenTrue += hit.TakenTrue
		out.TakenFalse += hit.TakenFalse
	}
	if dst.Conditions == nil {
		dst.Conditions = maps.Clone(src.Conditions)
		return
	}
	for id, hit := range src.Conditions {
		out := dst.Conditions[id]
		if out == nil {
			dst.Conditions[id] = hit
			continue
		}
		for _, vector := range hit.Vectors {
			i := slices.IndexFunc(out.Vectors, func(previous *pongoplain.ConditionVector) bool {
				return previous.Decision == vector.Decision && previous.Partition == vector.Partition &&
					slices.Equal(previous.Atoms, vector.Atoms) && slices.Equal(previous.Path, vector.Path)
			})
			if i < 0 {
				out.Vectors = append(out.Vectors, vector)
			} else {
				out.Vectors[i].Count += vector.Count
			}
		}
	}
}

// MergeRuleRecording joins a completed fork in occurrence order.
func (t *CoverageTracker) MergeRuleRecording(fork *CoverageTracker) {
	dst, src := t.ruleRec, fork.ruleRec
	dst.Mu.Lock()
	defer dst.Mu.Unlock()
	for key, hit := range src.Hits {
		if out := dst.Hits[key]; out != nil {
			out.TakenTrue += hit.TakenTrue
			out.TakenFalse += hit.TakenFalse
			out.ScenarioTrue += hit.ScenarioTrue
			out.ScenarioFalse += hit.ScenarioFalse
		} else {
			dst.Hits[key] = hit
		}
	}
	if dst.Conditions == nil {
		dst.Conditions = maps.Clone(src.Conditions)
		return
	}
	for key, hit := range src.Conditions {
		out := dst.Conditions[key]
		if out == nil {
			dst.Conditions[key] = hit
			continue
		}
		for _, vector := range hit.Vectors {
			i := slices.IndexFunc(out.Vectors, func(previous *oar.RuleConditionVector) bool {
				return previous.Decision == vector.Decision && previous.Partition == vector.Partition &&
					slices.Equal(previous.Atoms, vector.Atoms)
			})
			if i < 0 {
				out.Vectors = append(out.Vectors, vector)
			} else {
				out.Vectors[i].Count += vector.Count
			}
		}
		for _, message := range hit.Errors {
			if !slices.Contains(out.Errors, message) {
				out.Errors = append(out.Errors, message)
			}
		}
		if len(hit.Errors) > 0 {
			out.Handled = hit.Handled
		}
	}
}

// ObserveOutputs passes each completed render's template name, output, and
// provenance observation (emitted host values, dynamic output spans, and
// observation status) to observe, for this tracker and its forks. Set it before
// Install or Fork.
func (t *CoverageTracker) ObserveOutputs(observe func(name, out string, obs pongoplain.OutputObservation)) {
	t.templateRec.Mu.Lock()
	t.templateRec.ObserveOutput = observe
	t.templateRec.Mu.Unlock()
}
