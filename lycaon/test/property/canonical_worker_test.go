// Package property holds cross-package property tests.
package property

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
	"pgregory.net/rapid"
)

func TestOneCanonicalWorkerCard(tb *testing.T) {
	ctx := context.Background()

	store := storetest.New(tb, testdbseed.DefaultProjectID)
	rapid.Check(tb, func(t *rapid.T) {
		mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
		sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		failErr(t, "create session", err)
		defer func() { failErr(t, "delete property session", store.Sessions.Delete(ctx, sess.ID)) }()

		jobID := uuid.NewString()
		childSessionID := "child-" + jobID
		testdbseed.InsertWorkerJob(tb, store.DB(), jobID, childSessionID)
		canonicalID := uuid.NewString()
		enqueue := `{"job_id":"` + jobID + `","status":"enqueued"}`
		failErr(t, "seed canonical row", store.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:         canonicalID,
			Role:       api.MessageRoleTool,
			Content:    enqueue,
			ToolResult: &api.ToolResult{Tool: "task", Content: enqueue, Dispatch: &api.WorkerDispatch{WorkerID: jobID}},
		}))
		canonicalOrd := mustFindMessage(t, ctx, store, sess.ID, canonicalID).Ord

		statusGen := rapid.SampledFrom(api.AllWorkerSummaryStatusValues())
		stepCount := rapid.IntRange(1, 6).Draw(t, "steps")
		var lastStatus api.WorkerSummaryStatus
		var lastEnvelope string
		var terminalEmitted bool
		for i := 0; i < stepCount; i++ {
			status := statusGen.Draw(t, "status_"+strconv.Itoa(i))
			agentType := "implementer"
			envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
				JobID:          jobID,
				ChildSessionID: childSessionID,
				AgentType:      agentType,
				State:          string(status),
				Summary:        "step-" + strconv.Itoa(i),
			})
			ws := &api.WorkerSummaryMeta{
				WorkerID:       jobID,
				ChildSessionID: childSessionID,
				AgentType:      agentType,
				Status:         status,
				Envelope:       envelope,
			}
			isNonterminal := status == api.WorkerSummaryStatusHeld || status == api.WorkerSummaryStatusNeedsDecision
			if isNonterminal {
				failErr(t, "project nonterminal worker occurrence", mgr.Workers.Cards.ProjectOccurrence(ctx, sess.ID, jobID, "occ-"+strconv.Itoa(i), ws))
				lastStatus = status
				lastEnvelope = envelope
			} else {
				failErr(t, "project terminal worker card", mgr.Workers.Cards.Project(ctx, sess.ID, jobID, ws))
				if !terminalEmitted {
					terminalEmitted = true
					lastStatus = status
					lastEnvelope = envelope
				}
			}
		}

		all, err := store.Transcript.GetMessages(ctx, sess.ID)
		failErr(t, "get messages", err)
		toolRows := 0
		terminalRows := 0
		var canonical *api.Message
		for i := range all {
			if all[i].Role == api.MessageRoleTool && all[i].ToolResult != nil &&
				all[i].ToolResult.Dispatch != nil && all[i].ToolResult.Dispatch.WorkerID == jobID {
				toolRows++
				canonical = &all[i]
			}
			if all[i].Role == api.MessageRoleUser && all[i].Origin == api.MessageOriginHost &&
				all[i].WorkerSummary != nil && all[i].WorkerSummary.WorkerID == jobID &&
				all[i].WorkerSummary.Status != api.WorkerSummaryStatusHeld && all[i].WorkerSummary.Status != api.WorkerSummaryStatusNeedsDecision {
				terminalRows++
			}
		}
		if toolRows != 1 {
			t.Fatalf("tool rows for job = %d want 1 — one canonical dispatch row per job (projected %d steps)", toolRows, stepCount)
		}
		if terminalEmitted && terminalRows != 1 {
			t.Fatalf("terminal summary rows for job = %d want 1 (idempotent terminal delivery)", terminalRows)
		}
		if canonical.ID != canonicalID {
			t.Fatalf("canonical id mutated: was %s now %s", canonicalID, canonical.ID)
		}
		if canonical.Ord != canonicalOrd {
			t.Fatalf("canonical ord mutated: was %d now %d — ord is the immutable creation ordinal", canonicalOrd, canonical.Ord)
		}
		if canonical.Content != enqueue || canonical.WorkerSummary != nil {
			t.Fatalf("stored dispatch row mutated: content=%q summary=%#v", canonical.Content, canonical.WorkerSummary)
		}

		// Transcript page projection projects the latest summary onto the one canonical card.
		page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 50})
		failErr(t, "get transcript page", err)
		var projectedCard *api.Message
		for i := range page.Messages {
			if page.Messages[i].ID == canonicalID {
				projectedCard = &page.Messages[i]
			}
		}
		if projectedCard == nil || projectedCard.WorkerSummary == nil {
			t.Fatalf("transcript page missing projected worker summary on canonical card %s: %+v", canonicalID, page.Messages)
		}
		if projectedCard.WorkerSummary.Status != lastStatus || projectedCard.WorkerSummary.Envelope != lastEnvelope {
			t.Fatalf("projected card = (%s, %q) want (%s, %q)", projectedCard.WorkerSummary.Status, projectedCard.WorkerSummary.Envelope, lastStatus, lastEnvelope)
		}
	})
}
