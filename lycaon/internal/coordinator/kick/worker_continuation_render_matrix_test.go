package kick_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestWorkerContinuationRenderMatrix renders the worker continuation prompt
// surfaces (worker-round, worker-messages, coordinator-worker-task-finished,
// and coordinator-leg-finished) across their host-fact axes alongside the
// Cartesian promptrender suite.
func TestWorkerContinuationRenderMatrix(t *testing.T) {
	anchortestsetup.Install()
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	inj := prompts.NewInjectRenderer(pe)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)

	coordTools := []string{"promote_overlay", "reject_overlay", "instruct_worker", "update_progress", "wait", "recall", "workflow_advance"}
	loaded := map[string]bool{}
	for _, tool := range coordTools {
		loaded[tool] = true
	}
	coordReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, coordTools, loaded),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coord", err)

	t.Run("worker_round", func(t *testing.T) {
		cases := []struct {
			name  string
			frame inject.WorkerRoundFrame
		}{
			{
				name: "dispatch/brief-only/fresh/default-0",
				frame: inject.WorkerRoundFrame{
					Ordinal: 1, StartedBy: string(api.WorkerRoundStartedByDispatch),
					Charter:      api.WorkerTaskCharter{Goal: "Fix parser."},
					ResultsAhead: workerrecords.DefaultResultsAhead, UnhandledResults: 0,
				},
			},
			{
				name: "instruction/brief+one/retained-open/prior-blocked/default-1",
				frame: inject.WorkerRoundFrame{
					Ordinal: 2, StartedBy: string(api.WorkerRoundStartedByInstruction),
					Charter:      api.WorkerTaskCharter{Goal: "Fix parser."},
					Instructions: []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Use the helper."}},
					Workspace:    "retained", PriorChange: "open", EarlierResults: []string{"res-1"},
					PriorLegStatus: "blocked", ResultsAhead: workerrecords.DefaultResultsAhead, UnhandledResults: 1,
				},
			},
			{
				name: "continuation/brief+two/retained-shelved/delivered/carried-2/at-limit",
				frame: inject.WorkerRoundFrame{
					Ordinal: 3, StartedBy: string(api.WorkerRoundStartedByContinuation),
					Charter:      api.WorkerTaskCharter{Goal: "Fix parser."},
					Instructions: []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Keep API."}, {Worker: "coordinator", Seq: 2, Body: "Add tests."}},
					Workspace:    "retained", PriorChange: "shelved", EarlierResults: []string{"res-1", "res-2"},
					DeliveredResult: "res-2", PriorLegStatus: "partial",
					CarriedSubscriptions: []string{"watch-1", "watch-2"},
					ResultsAhead:         workerrecords.DefaultResultsAhead, UnhandledResults: workerrecords.DefaultResultsAhead,
				},
			},
			{
				name: "continuation/instructions-only/refreshed-landed/zero-ahead",
				frame: inject.WorkerRoundFrame{
					Ordinal: 2, StartedBy: string(api.WorkerRoundStartedByContinuation),
					Instructions:    []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Proceed to part 2."}},
					Workspace:       "refreshed", PriorChange: "landed", EarlierResults: []string{"res-1"},
					DeliveredResult: "res-1", PriorLegStatus: "partial",
					ResultsAhead: 0, UnhandledResults: 0,
				},
			},
			{
				name: "instruction/brief-only/reset-rejected/high-below",
				frame: inject.WorkerRoundFrame{
					Ordinal: 2, StartedBy: string(api.WorkerRoundStartedByInstruction),
					Charter:        api.WorkerTaskCharter{Goal: "Fix parser."},
					Workspace:      "reset", PriorChange: "rejected", EarlierResults: []string{"res-1"},
					PriorLegStatus: "complete", ResultsAhead: 20, UnhandledResults: 5,
				},
			},
		}
		for _, tc := range cases {
			block := inject.RenderWorkerRoundBlock(t.Context(), inj, "sess-cont", tc.frame)
			if strings.TrimSpace(block.Header) == "" {
				t.Fatalf("%s: empty worker-round header", tc.name)
			}
			t.Logf("[worker-round | %s]\n%s\n", tc.name, block.Header)
		}
	})

	t.Run("worker_messages", func(t *testing.T) {
		workerBlock := inject.RenderWorkerMessagesBlock(t.Context(), inj, "sess-cont", "worker",
			[]inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Keep the signature."}}, true)
		if !strings.Contains(workerBlock.Header, "opens your next round") {
			t.Fatalf("worker-messages missing next-round rule:\n%s", workerBlock.Header)
		}
		t.Logf("[worker-messages | worker, 1 instruction, more=true]\n%s\n", workerBlock.Header)

		coordBlock := inject.RenderWorkerMessagesBlock(t.Context(), inj, "sess-cont", "coordinator",
			[]inject.WorkerMessageLine{{Worker: "fixer", Seq: 1, Body: "Ready for review.", NeedsReply: true}}, false)
		if strings.TrimSpace(coordBlock.Header) == "" {
			t.Fatalf("coordinator worker-messages empty")
		}
		t.Logf("[worker-messages | coordinator, 1 message, needs_reply]\n%s\n", coordBlock.Header)
	})

	t.Run("coordinator_result_notices", func(t *testing.T) {
		type outcome struct {
			label   string
			status  string
			next    int
			refused string
		}
		outcomes := []outcome{
			{label: "complete/stopped", status: "complete"},
			{label: "partial/next_round=2", status: "partial", next: 2},
			{label: "blocked/stopped", status: "blocked"},
		}
		for _, ref := range workerstate.AllNextRefusals {
			outcomes = append(outcomes, outcome{
				label:   fmt.Sprintf("partial/refused=%s", ref),
				status:  "partial",
				refused: string(ref),
			})
		}
		for _, oc := range outcomes {
			notice := map[string]any{
				"worker":        "fixer",
				"leg_status":    oc.status,
				"result_handle": "res-1",
				"disposition":   "pending",
				"acknowledged":  false,
				"changed":       []string{"src/part.go"},
			}
			legVars := map[string]any{
				"leg_id":     "leg-1",
				"round":      1,
				"result_id":  "res-1",
				"leg_status": oc.status,
			}
			if oc.next > 0 {
				notice["next_round"] = oc.next
				legVars["next_round"] = oc.next
			}
			if oc.refused != "" {
				notice["next_refused"] = oc.refused
				legVars["next_refused"] = oc.refused
			}
			data := map[string]any{"worker_result": notice}
			prompts.MergeCoordinatorKickVarsForTools(data, coordReader)
			taskOut, err := pe.RenderKick(t.Context(), coordReader, "coordinator-worker-task-finished", data)
			testutil.FailErr(t, "task-finished "+oc.label, err)
			t.Logf("[coordinator-worker-task-finished | %s]\n%s\n", oc.label, strings.TrimSpace(strings.SplitN(taskOut, "\n", 2)[0]))

			prompts.MergeCoordinatorKickVarsForTools(legVars, coordReader)
			legOut, err := pe.RenderKick(t.Context(), coordReader, "coordinator-leg-finished", legVars)
			testutil.FailErr(t, "leg-finished "+oc.label, err)
			t.Logf("[coordinator-leg-finished | %s]\n%s\n", oc.label, strings.TrimSpace(strings.SplitN(legOut, "\n", 2)[0]))
		}
	})
}
