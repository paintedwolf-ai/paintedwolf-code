package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerResultProjection struct {
	task workeroutcomes.SummaryInput
}

func (s stubWorkerResultProjection) TaskByID(string) (workeroutcomes.SummaryInput, bool) {
	return s.task, true
}

func (s stubWorkerResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, r api.WorkerResult) (string, error) {
	return r.Status, nil
}

func (s stubWorkerResultProjection) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (s stubWorkerResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func (s stubWorkerResultProjection) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

func TestSessionOutcomeBridgePassesWatchesOnWhenNextRoundExists(t *testing.T) {
	task := workeroutcomes.SummaryInput{
		JobID:           "job-1",
		ParentSessionID: "parent-1",
		ChildSessionID:  "child-1",
	}

	var continuedFrom, continuedTo, retiredJob string
	bridge := &SessionOutcomeBridge{
		Results: stubWorkerResultProjection{task: task},
		NextRoundJobID: func(_ context.Context, jobID string) string {
			if jobID == "job-1" {
				return "job-2"
			}
			return ""
		},
		OnJobContinued: func(_ context.Context, _, fromJobID, toJobID string) {
			continuedFrom, continuedTo = fromJobID, toJobID
		},
		OnJobRetired: func(_ context.Context, _, jobID string) {
			retiredJob = jobID
		},
	}

	err := bridge.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)})
	testutil.FailErr(t, "complete job-1 with next round", err)
	if continuedFrom != "job-1" || continuedTo != "job-2" {
		t.Fatalf("expected OnJobContinued(job-1 -> job-2), got (%q -> %q)", continuedFrom, continuedTo)
	}
	if retiredJob != "" {
		t.Fatalf("expected OnJobRetired not called when next round exists, got %q", retiredJob)
	}

	// When no next round exists, OnJobRetired is called.
	continuedFrom, continuedTo, retiredJob = "", "", ""
	err = bridge.OnWorkerComplete(t.Context(), "job-2", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	testutil.FailErr(t, "complete job-2 without next round", err)
	if continuedFrom != "" || continuedTo != "" {
		t.Fatalf("expected OnJobContinued not called without next round, got (%q -> %q)", continuedFrom, continuedTo)
	}
	if retiredJob != "job-2" {
		t.Fatalf("expected OnJobRetired(job-2), got %q", retiredJob)
	}

	// OnWorkerFailed always retires.
	continuedFrom, continuedTo, retiredJob = "", "", ""
	err = bridge.OnWorkerFailed(t.Context(), "job-1", errors.New("boom"))
	testutil.FailErr(t, "fail job-1", err)
	if retiredJob != "job-1" || continuedFrom != "" {
		t.Fatalf("expected OnJobRetired(job-1) on failure, got retired=%q continued=%q", retiredJob, continuedFrom)
	}

	// needs_decision neither retires nor transfers.
	continuedFrom, continuedTo, retiredJob = "", "", ""
	err = bridge.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)})
	testutil.FailErr(t, "suspend job-1 for decision", err)
	if retiredJob != "" || continuedFrom != "" {
		t.Fatalf("expected no watch transition on needs_decision, got retired=%q continued=%q", retiredJob, continuedFrom)
	}
}

func TestContinuationEntryFactsCarriedSubscriptions(t *testing.T) {
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})
	inj := prompts.NewInjectRenderer(pe)

	withoutSubs, err := RenderWorkerContinuationEntry(t.Context(), inj, "sess-1", ContinuationEntryFacts{
		Brief:           "Keep going.",
		DeliveredResult: "res-1",
	})
	testutil.FailErr(t, "render without carried subscriptions", err)
	if strings.Contains(withoutSubs, "watch-1") {
		t.Fatalf("expected no subscription handles when none carried, got %q", withoutSubs)
	}

	withSubs, err := RenderWorkerContinuationEntry(t.Context(), inj, "sess-1", ContinuationEntryFacts{
		Brief:                "Keep going.",
		DeliveredResult:      "res-1",
		CarriedSubscriptions: []string{"watch-1", "watch-2"},
	})
	testutil.FailErr(t, "render with carried subscriptions", err)
	if !strings.Contains(withSubs, "`watch-1`, `watch-2`") {
		t.Fatalf("expected carried subscription handles in continuation entry, got %q", withSubs)
	}
}
