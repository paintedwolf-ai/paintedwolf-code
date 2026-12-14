package oar

import (
	"context"
	"maps"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func TestScopedRuleObservationKeepsConcurrentWitnessesSeparate(t *testing.T) {
	rule := &Rule{
		ID: "SCOPED", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce",
		When: "tool == 'read' || tool == 'write'",
		Copy: Copy{Title: "warning", Fix: "{{ " + NextStepsFact + " }}"},
		NextSteps: &NextSteps{Steps: []NextStep{{
			When: "paintedwolf.worker_leg", Tool: "recall", Say: "{% if load %}{{ load }}, then {% endif %}{{ call }}",
		}}},
	}
	type observations struct {
		recorder *RuleBranchRecorder
		steps    []ResolvedSteps
		result   *PipelineResult
		err      error
	}
	newObservations := func(label string) *observations {
		return &observations{recorder: &RuleBranchRecorder{
			ObserveConditions: true, Label: func() string { return label },
		}}
	}
	evaluate := func(ctx context.Context, tool string, worker bool, out *observations) {
		pipeline := NewGuardPipeline(NewRuleSet([]*Rule{rule}), nil, nil)
		pipeline.EnableAnchor(AnchorToolPreInvoke)
		gc := reachContext(toolreach.Offered([]string{"recall"}))
		gc.ObserveToolCall(tool, nil)
		gc.Session.WorkerLeg = worker
		out.result, out.err = pipeline.EvaluateBlock(ctx, AnchorToolPreInvoke, gc)
	}
	restore := ActiveRuleBranchRecorder.Load()
	t.Cleanup(func() { ActiveRuleBranchRecorder.Store(restore) })
	tools := []string{"read", "write"}
	reference := make([]*observations, len(tools))
	for i, tool := range tools {
		result := newObservations(tool)
		ActiveRuleBranchRecorder.Store(result.recorder)
		ActiveNextStepObservers.Store(result, NextStepObserver(func(_ *Rule, steps ResolvedSteps) {
			result.steps = append(result.steps, steps)
		}))
		evaluate(t.Context(), tool, i == 0, result)
		ActiveNextStepObservers.Delete(result)
		testutil.FailErr(t, "evaluate unscoped witness", result.err)
		reference[i] = result
	}

	type observationKey struct{}
	dispatcher := &RuleBranchRecorder{
		SelectRecorder: func(ctx context.Context) *RuleBranchRecorder {
			out, _ := ctx.Value(observationKey{}).(*observations)
			if out == nil {
				return nil
			}
			return out.recorder
		},
		SelectNextSteps: func(ctx context.Context) NextStepObserver {
			out, _ := ctx.Value(observationKey{}).(*observations)
			if out == nil {
				return nil
			}
			return func(_ *Rule, steps ResolvedSteps) { out.steps = append(out.steps, steps) }
		},
	}
	ActiveRuleBranchRecorder.Store(dispatcher)
	var broadcasts atomic.Int32
	ActiveNextStepObservers.Store(t.Name(), NextStepObserver(func(*Rule, ResolvedSteps) { broadcasts.Add(1) }))
	t.Cleanup(func() { ActiveNextStepObservers.Delete(t.Name()) })

	start := make(chan struct{})
	var group sync.WaitGroup
	scoped := make([]*observations, len(tools))
	for i, tool := range tools {
		result := newObservations(tool)
		scoped[i] = result
		ctx := context.WithValue(t.Context(), observationKey{}, result)
		group.Go(func() {
			<-start
			evaluate(ctx, tool, i == 0, result)
		})
	}
	close(start)
	group.Wait()

	if len(dispatcher.Hits) != 0 || len(dispatcher.Conditions) != 0 || broadcasts.Load() != 0 {
		t.Fatalf("scoped witnesses leaked to unscoped observation: branches=%d conditions=%d steps=%d",
			len(dispatcher.Hits), len(dispatcher.Conditions), broadcasts.Load())
	}
	for i, tool := range tools {
		got, want := scoped[i], reference[i]
		testutil.FailErr(t, "evaluate scoped witness", got.err)
		if got.result.Decision == nil || want.result.Decision == nil {
			t.Fatalf("%s: decisions = %+v, %+v", tool, got.result.Decision, want.result.Decision)
		}
		a, b := got.result.Decision, want.result.Decision
		if a.Rule != b.Rule || a.Code != b.Code || a.Effect != b.Effect || !maps.Equal(a.Copy, b.Copy) ||
			!reflect.DeepEqual(got.result.Trace, want.result.Trace) {
			t.Fatalf("%s: scoped decision or trace differs from unscoped: %+v versus %+v", tool, got.result, want.result)
		}
		if len(got.steps) != 1 || len(want.steps) != 1 || len(got.steps[0].Resolutions) != 1 ||
			!reflect.DeepEqual(got.steps, want.steps) {
			t.Fatalf("%s: scoped steps = %+v, want one matching resolution %+v", tool, got.steps, want.steps)
		}
		if !reflect.DeepEqual(got.recorder.Hits, want.recorder.Hits) || len(got.recorder.Conditions) != len(want.recorder.Conditions) ||
			len(got.recorder.Conditions) != 2 {
			t.Fatalf("%s: scoped branch observations differ", tool)
		}
		for site, hit := range want.recorder.Conditions {
			actual := got.recorder.Conditions[site]
			if actual == nil || !reflect.DeepEqual(actual.Vectors, hit.Vectors) {
				t.Fatalf("%s: scoped vectors at %s = %+v, want %+v", tool, site, actual, hit.Vectors)
			}
		}
		t.Logf("%s decision=%s/%s next_step=%s branch_hits=%d condition_sites=%d", tool,
			a.Effect, a.Code, got.steps[0].Resolutions[0].Outcome, len(got.recorder.Hits), len(got.recorder.Conditions))
	}
}

func TestStepObservationKeepsTheOccurrenceDeclaration(t *testing.T) {
	installed := InstalledEngineDeclaration()
	reloaded := *installed
	reloaded.HostFacts = nil
	for _, fact := range installed.HostFacts {
		if fact.Name != "paintedwolf.worker_leg" {
			reloaded.HostFacts = append(reloaded.HostFacts, fact)
		}
	}
	testutil.FailErr(t, "reload declaration without worker fact", InstallEngineDeclaration(&reloaded))
	t.Cleanup(func() { testutil.FailErr(t, "restore worker declaration", InstallEngineDeclaration(installed)) })
	recorder := &RuleBranchRecorder{ObserveConditions: true}
	previous := ActiveRuleBranchRecorder.Swap(recorder)
	t.Cleanup(func() { ActiveRuleBranchRecorder.Store(previous) })

	rule := &Rule{ID: "REACH", NextSteps: &NextSteps{Steps: []NextStep{{
		When: "paintedwolf.worker_leg", Tool: "recall", Say: "{{ call }}",
	}}}}
	for _, worker := range []bool{true, false} {
		gc := reachContext(toolreach.Offered([]string{"recall"}))
		gc.CaptureDeclaration(installed)
		gc.Session.WorkerLeg = worker
		result := ResolveNextSteps(t.Context(), rule, gc)
		testutil.FailErr(t, "resolve step with captured declaration", result.Err)
		if (len(result.Calls) > 0) != worker {
			t.Fatalf("worker=%t resolved %+v", worker, result)
		}
	}
	hit := recorder.Conditions["REACH#steps[0].when"]
	if hit == nil || len(hit.Vectors) != 2 || !hit.Vectors[0].Recomposes || !hit.Vectors[1].Recomposes || !hit.Vectors[0].Decision || hit.Vectors[1].Decision {
		t.Fatalf("step observations diverged from captured reach decisions: %+v", hit)
	}
}
