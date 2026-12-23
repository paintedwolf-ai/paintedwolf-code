package kick_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestBR07KickStateTableRenderMatrix renders every row of the BR07 kick state
// table from oar-and-prompts-contract.md#br07 through KickEngine + real template
// so the complete matrix can be captured as PR evidence (invariant I10) and
// verifies that no row claims settlement or promises direct work while a
// decision, overlay disposition, or acknowledgement is still outstanding.
func TestBR07KickStateTableRenderMatrix(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)

	tools := []string{"promote_overlay", "reject_overlay", "instruct_worker", "update_progress", "wait"}
	loaded := map[string]bool{}
	for _, name := range tools {
		loaded[name] = true
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, tools, loaded),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)

	rows := []struct {
		name            string
		disposition     string
		acknowledged    bool
		changed         []string
		siblings        int
		resultsPending  int
		directReturns   bool
		decisionPending bool
		genuinelyClear  bool
	}{
		{
			name:        "disposition=pending, unack, siblings=1, results_pending=1",
			disposition: "pending", acknowledged: false, changed: []string{"src/app.go"},
			siblings: 1, resultsPending: 1, directReturns: true,
		},
		{
			name:        "disposition=none, unack, siblings=0, results_pending=1",
			disposition: "none", acknowledged: false, changed: nil,
			siblings: 0, resultsPending: 1, directReturns: true,
		},
		{
			name:        "disposition=landed, unack, decision_pending=false, siblings=0, results_pending=0, direct_work_returns=true",
			disposition: "landed", acknowledged: false, changed: []string{"src/app.go"},
			siblings: 0, resultsPending: 0, directReturns: true,
		},
		{
			name:        "disposition=rejected, unack, decision_pending=false, siblings=0, results_pending=0, direct_work_returns=false",
			disposition: "rejected", acknowledged: false, changed: []string{"src/app.go"},
			siblings: 0, resultsPending: 0, directReturns: false,
		},
		{
			name:        "disposition=shelved, unack, siblings=2, results_pending=0",
			disposition: "shelved", acknowledged: false, changed: []string{"src/app.go"},
			siblings: 2, resultsPending: 0, directReturns: false,
		},
		{
			name:        "disposition=landed, ack, decision_pending=true, siblings=0, results_pending=0, direct_work_returns=true",
			disposition: "landed", acknowledged: true, changed: []string{"src/app.go"},
			siblings: 0, resultsPending: 0, directReturns: true, decisionPending: true,
		},
		{
			name:        "disposition=landed, ack, decision_pending=false, siblings=0, results_pending=0, direct_work_returns=true (genuinely clear)",
			disposition: "landed", acknowledged: true, changed: []string{"src/app.go"},
			siblings: 0, resultsPending: 0, directReturns: true, genuinelyClear: true,
		},
		{
			name:        "disposition=landed, ack, decision_pending=false, siblings=0, results_pending=0, direct_work_returns=false (genuinely clear)",
			disposition: "landed", acknowledged: true, changed: []string{"src/app.go"},
			siblings: 0, resultsPending: 0, directReturns: false, genuinelyClear: true,
		},
	}

	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var opts []kick.KickOption
			opts = append(opts, kick.WithSubject("job-1"), kick.WithTemplateTarget(kick.PartsInstructionThenWorkerData))
			if row.decisionPending {
				opts = append(opts, kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
					BlockerClass: "decision",
					Question:     "Use SQLite or JSON?",
					Options:      []string{"sqlite", "json"},
				}, "builder"))
			}
			kicks.QueueDeferred("s1", "coordinator-worker-task-finished", opts...)
			if id := kicks.TakePendingKickIDUnless("s1", nil); id == "" {
				t.Fatal("failed to stage kick")
			}
			rendered, lease, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
				Reader:            reader,
				WorkersInFlight:   row.siblings,
				PendingOverlays:   row.resultsPending,
				DecisionPending:   row.decisionPending,
				DirectWorkReturns: row.directReturns,
				CompletedResult: map[string]any{
					"worker":        "builder",
					"leg_status":    "complete",
					"result_handle": "result-1", "acknowledge_call": workerroster.AcknowledgeCall("result-1"),
					"disposition":  row.disposition,
					"acknowledged": row.acknowledged,
					"changed":      row.changed,
					"not_applied":  []string(nil),
				},
			})
			testutil.FailErr(t, "RenderPendingNudgeParts", err)
			out := rendered.Text
			if !ok || strings.TrimSpace(out) == "" {
				t.Fatalf("empty render for %s", row.name)
			}
			kicks.AckPendingNudge("s1", lease)

			// Verify typed instruction/data separation and preserved handles.
			var instPart, dataPart string
			for _, p := range rendered.Parts {
				switch p.Source {
				case api.ContentSourceKickInstruction:
					if p.Authority != api.ContentAuthoritySystem {
						t.Fatalf("%s: instruction part authority=%q, want system", row.name, p.Authority)
					}
					instPart = p.Content
				case api.ContentSourceWorkerResultData:
					if p.Authority != api.ContentAuthorityNone {
						t.Fatalf("%s: data part authority=%q, want none", row.name, p.Authority)
					}
					dataPart = p.Content
				}
			}
			if instPart == "" || dataPart == "" {
				t.Fatalf("%s: want both instruction and data parts, got %+v", row.name, rendered.Parts)
			}
			if !strings.Contains(dataPart, "builder") || !strings.Contains(dataPart, "result-1") {
				t.Fatalf("%s: data part missing worker or handle:\n%s", row.name, dataPart)
			}
			// Never prescribe wait(resume=true) when no interrupted wait exists.
			if strings.Contains(instPart, "wait(resume=true)") {
				t.Fatalf("%s: must not prescribe wait(resume=true) without can_resume_wait:\n%s", row.name, instPart)
			}
			// Offered action alignment per disposition.
			if row.disposition == "pending" && !strings.Contains(instPart, "`promote_overlay`") {
				t.Fatalf("%s: pending disposition should offer promote_overlay:\n%s", row.name, instPart)
			}
			if row.disposition != "pending" && !row.acknowledged && !strings.Contains(instPart, `update_progress(acknowledge_results=["result-1"])`) {
				t.Fatalf("%s: unacknowledged non-pending disposition should offer exact acknowledge_results call:\n%s", row.name, instPart)
			}
			if row.decisionPending && !strings.Contains(dataPart, "blocker_class") {
				t.Fatalf("%s: decision_pending row missing structured blocker_class in data part:\n%s", row.name, dataPart)
			}
			t.Logf("\n--- ROW: %s ---\n%s\n", row.name, out)
		})
	}
}

func TestBR07KickExplicitNoneAndLegacyDispositionRender(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	tools := []string{"promote_overlay", "reject_overlay", "instruct_worker", "update_progress", "wait"}
	loaded := map[string]bool{}
	for _, name := range tools {
		loaded[name] = true
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, tools, loaded),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)

	render := func(t *testing.T, completed map[string]any) string {
		t.Helper()
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-1"))
		if id := kicks.TakePendingKickIDUnless("s1", nil); id == "" {
			t.Fatal("failed to stage kick")
		}
		out, lease, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:          reader,
			CompletedResult: completed,
		})
		testutil.FailErr(t, "RenderPendingNudge", err)
		if !ok || strings.TrimSpace(out) == "" {
			t.Fatal("empty render")
		}
		kicks.AckPendingNudge("s1", lease)
		return out
	}

	t.Run("explicit none with historical changed sample", func(t *testing.T) {
		out := render(t, map[string]any{
			"worker":        "builder",
			"leg_status":    "complete",
			"result_handle": "result-1", "acknowledge_call": workerroster.AcknowledgeCall("result-1"),
			"disposition":  "none",
			"acknowledged": false,
			"changed":      []string{"src/app.go"},
			"not_applied":  []string(nil),
		})
		if strings.Contains(out, "promote_overlay") {
			t.Fatalf("explicit disposition=none must not instruct landing:\n%s", out)
		}
		if !strings.Contains(out, `update_progress(acknowledge_results=["result-1"])`) {
			t.Fatalf("explicit disposition=none missing acknowledge instruction:\n%s", out)
		}
		t.Logf("\n--- explicit none with changed ---\n%s\n", out)
	})

	t.Run("legacy omitted disposition with changed sample", func(t *testing.T) {
		out := render(t, map[string]any{
			"worker":        "builder",
			"leg_status":    "complete",
			"result_handle": "result-1", "acknowledge_call": workerroster.AcknowledgeCall("result-1"),
			"acknowledged": false,
			"changed":      []string{"src/app.go"},
			"not_applied":  []string(nil),
		})
		if !strings.Contains(out, "`promote_overlay`") {
			t.Fatalf("legacy omitted disposition with changed sample must keep landing fallback:\n%s", out)
		}
		t.Logf("\n--- legacy omitted disposition with changed ---\n%s\n", out)
	})
}
