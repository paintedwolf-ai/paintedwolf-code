package promptloop

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettleAssistantStreamTurnRetainsSessionAreaAddressesAndDropsToolOnlyMentions(t *testing.T) {
	areas := projectroot.SessionAreas{
		Scratch: "/tmp/pw-test/scratch/sess-alpha",
		Output:  "/tmp/pw-test/output/sess-alpha",
	}
	dashTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "tmp/pw-test/scratch/sess-alpha/dashboard.json",
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-dash",
	}
	outTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "tmp/pw-test/output/sess-alpha/prog.stdout",
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-out",
	}
	toolOnlyTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "tmp/pw-test/scratch/sess-alpha/tool-only.json",
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-tool-only",
	}

	cases := []struct {
		name     string
		spelling string
		target   api.NavigationTarget
	}{
		{name: "dollar scratch", spelling: "$scratch/dashboard.json", target: dashTarget},
		{name: "at scratch", spelling: "@scratch/dashboard.json", target: dashTarget},
		{name: "dollar output", spelling: "$output/prog.stdout", target: outTarget},
		{name: "at output", spelling: "@output/prog.stdout", target: outTarget},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
			testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, dir)
			repos := store.NewSQL(db)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			exec, err := repos.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}"})
			testutil.FailErr(t, "begin turn", err)

			placeholder := api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, CreatedAt: time.Now().UTC()}
			testutil.FailErr(t, "append placeholder", repos.Transcript.AppendMessages(ctx, sess.ID, placeholder))

			loop := NewPromptLoopForTest(PromptLoopDeps{Projection: ProjectionDeps{
				SettleModelOutput: repos.Turns.SettleModelOutput,
				UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
					_, err := repos.Transcript.UpdateMessage(ctx, sessionID, messageID, msg)
					return err
				},
			}})

			req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{
				Messages: []api.Message{{
					Role:    api.MessageRoleTool,
					Content: "wrote " + tc.spelling + " and $scratch/tool-only.json",
					SourceContext: &api.SourceContext{
						Locations: []api.NavigationTarget{tc.target, toolOnlyTarget},
					},
				}},
			})
			capture.WithSessionAreas(areas, nil)
			req.CaptureSources()

			completion := &modelcall.Completion{
				ProviderID:   "fixture",
				Model:        "fixture-model",
				Content:      "Inspect " + tc.spelling + ".",
				FinishReason: "eos",
				ToolCalls: []api.ToolCall{{
					ID:   "call-1",
					Name: "read",
					Args: map[string]any{"path": "$scratch/tool-only.json"},
				}},
			}
			completion.SourceContext = capture.ForCompletion(completion)
			if len(completion.SourceContext.Locations) != 2 {
				t.Fatalf("ForCompletion retained %+v, want both reply and tool-arg locations", completion.SourceContext.Locations)
			}

			state := &promptLoopTurnState{attemptID: exec.Attempt.ID}
			_, err = loop.Projection.settleAssistantStreamTurn(ctx, sess.ID, state, placeholder, completion, nil, uuid.NewString(), nextModelIteration(state), true, areas)
			testutil.FailErr(t, "settle assistant turn", err)

			reloaded, err := store.NewSQL(db).Transcript.GetMessage(ctx, sess.ID, placeholder.ID)
			testutil.FailErr(t, "reload settled message", err)
			if reloaded.SourceContext == nil || len(reloaded.SourceContext.Locations) != 1 || reloaded.SourceContext.Locations[0] != tc.target {
				t.Fatalf("reloaded SourceContext = %+v, want only %+v (tool-only must be dropped)", reloaded.SourceContext, tc.target)
			}

			p := &project.Project{ID: testdbseed.DefaultProjectID, Outside: project.Root{ID: "outside"}}
			refs := navigationref.BuildProjectPathReferences(p, reloaded.Content, reloaded.SourceContext, "", navigationref.BuildOptions{SessionAreas: areas})
			if len(refs) != 1 || refs[0].Status != api.NavigationResolved || refs[0].RootID != "outside" || refs[0].FileID != tc.target.FileID || refs[0].Path != tc.target.Path {
				t.Fatalf("reloaded refs = %+v, want resolved %+v", refs, tc.target)
			}
		})
	}
}

type capturingStreamLLM struct {
	reply string
}

func (s capturingStreamLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: s.reply}, nil
}

func (s capturingStreamLLM) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	req.CaptureSources()
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: s.reply, Done: true}
	close(ch)
	return ch, nil
}

func TestOverflowRecoveryPreservesSessionAndDeliveredWorkerAreas(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	parentAreas := projectroot.SessionAreas{Scratch: "/state/scratch/parent-s"}
	workerAreas := projectroot.SessionAreas{Scratch: "/state/scratch/worker-s"}
	parentRel, _ := parentAreas.ToOutsideRel("$scratch/parent.json")
	workerRel, _ := workerAreas.ToOutsideRel("$scratch/worker.json")
	missingRel := "state/scratch/missing-s/lost.json"

	parentTarget := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: parentRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent"}
	workerTarget := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: workerRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker"}
	missingTarget := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: missingRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-missing"}

	lookedUp := map[string]int{}
	model := &modelTurn{
		Deps: ModelDeps{
			SessionAreasFor: func(_ context.Context, id string) projectroot.SessionAreas {
				lookedUp[id]++
				switch id {
				case "parent":
					return parentAreas
				case "worker-1":
					return workerAreas
				default:
					return projectroot.SessionAreas{}
				}
			},
		},
	}

	padding := strings.Repeat("context filler ", 1200)
	rows := []api.Message{
		{ID: "req", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Inspect parent and worker outputs"},
		{
			ID: "tool-parent", Ord: 2, Role: api.MessageRoleTool,
			Content:       "Parent saved $scratch/parent.json " + padding,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentTarget}},
		},
		{
			ID: "worker-summary", Ord: 3, Role: api.MessageRoleTool,
			Content:       "Worker saved $scratch/worker.json " + padding,
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "worker-1", WorkerID: "job-1"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		},
		{
			ID: "missing-summary", Ord: 4, Role: api.MessageRoleTool,
			Content:       "Missing area $scratch/lost.json " + padding,
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "missing-worker", WorkerID: "job-2"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{missingTarget}},
		},
		{ID: "latest", Ord: 5, Role: api.MessageRoleAssistant, Content: "Ready to summarize $scratch/parent.json and $scratch/worker.json"},
	}

	got := model.recoverFromContextOverflow(t.Context(), &api.Session{ID: "parent", ProjectID: "p1"}, "parent", rows, nil, "", "provider", "model", 9000, &failure.ProviderContextTooSmallError{MaxContext: 2048})
	if len(got) == 0 {
		t.Fatal("recoverFromContextOverflow returned empty history")
	}
	if lookedUp["parent"] != 1 {
		t.Fatalf("parent SessionAreasFor calls = %d, want 1", lookedUp["parent"])
	}
	if lookedUp["worker-1"] != 1 {
		t.Fatalf("worker-1 SessionAreasFor calls = %d, want 1", lookedUp["worker-1"])
	}
	if lookedUp["missing-worker"] != 1 {
		t.Fatalf("missing-worker SessionAreasFor calls = %d, want 1", lookedUp["missing-worker"])
	}
}

func TestCompleteStreamWithOverflowRetryPreservesDeliveredWorkerAreas(t *testing.T) {
	parentAreas := projectroot.SessionAreas{Scratch: "/state/scratch/parent-s"}
	workerAreas := projectroot.SessionAreas{Scratch: "/state/scratch/worker-s"}
	parentRel, _ := parentAreas.ToOutsideRel("$scratch/parent.json")
	workerRel, _ := workerAreas.ToOutsideRel("$scratch/worker.json")
	parentTarget := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: parentRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent"}
	workerTarget := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: workerRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker"}

	lookedUp := map[string]int{}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Model: ModelDeps{
			LLM: capturingStreamLLM{reply: "See $scratch/parent.json and /state/scratch/worker-s/worker.json."},
			SessionAreasFor: func(_ context.Context, id string) projectroot.SessionAreas {
				lookedUp[id]++
				switch id {
				case "parent":
					return parentAreas
				case "worker-1":
					return workerAreas
				default:
					return projectroot.SessionAreas{}
				}
			},
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})

	sess := &api.Session{ID: "parent", ProjectID: "p1"}
	history := []api.Message{
		{
			ID: "m1", Role: api.MessageRoleTool,
			Content:       "Parent wrote $scratch/parent.json",
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentTarget}},
		},
		{
			ID: "m2", Role: api.MessageRoleTool,
			Content:       "Worker wrote $scratch/worker.json",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "worker-1", WorkerID: "job-1"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		},
	}

	comp, _, err := loop.Model.completeStreamWithOverflowRetry(
		t.Context(), sess, sess.ID, history, "coordinator", 0, 3, false, &promptLoopTurnState{}, nil, false,
	)
	testutil.FailErr(t, "completeStreamWithOverflowRetry", err)
	if comp.SourceContext == nil || len(comp.SourceContext.Locations) != 2 {
		t.Fatalf("completion SourceContext = %+v, want both parent and worker targets", comp.SourceContext)
	}
	if lookedUp["parent"] != 1 || lookedUp["worker-1"] != 1 {
		t.Fatalf("SessionAreasFor calls = %+v, want 1 each for parent and worker-1", lookedUp)
	}
}

func TestMidTurnNoteSourceContextBindsMentionedSessionAreasWithoutWidening(t *testing.T) {
	areas := projectroot.SessionAreas{
		ScratchDir: "/tmp/pw-test/scratch/sess-alpha",
		OutputDir:  "/tmp/pw-test/output/sess-alpha",
	}
	mentioned := api.NavigationTarget{
		RootID: api.OutsideProjectRootID,
		Path:   "tmp/pw-test/scratch/sess-alpha/report.json",
		Kind:   api.NavigationTargetKindFile,
	}
	unmentioned := api.NavigationTarget{
		RootID: api.OutsideProjectRootID,
		Path:   "tmp/pw-test/scratch/sess-alpha/unmentioned.json",
		Kind:   api.NavigationTargetKindFile,
	}
	st := &promptLoopTurnState{
		output: promptLoopTurnOutput{
			sourceContext: &api.SourceContext{
				Locations: []api.NavigationTarget{mentioned, unmentioned},
			},
		},
	}

	loop := New(Deps{
		Model: ModelDeps{
			SessionAreasFor: func(_ context.Context, id string) projectroot.SessionAreas {
				if id == "sess-1" {
					return areas
				}
				return projectroot.SessionAreas{}
			},
		},
	})

	for name, note := range map[string]string{
		"dollar_scratch": "Checked $scratch/report.json; ignored /etc/passwd and $scratch/missing.json.",
		"at_scratch":     "Checked @scratch/report.json; ignored /etc/passwd.",
	} {
		t.Run(name, func(t *testing.T) {
			got := loop.Closeout.midTurnNoteSourceContext(t.Context(), "sess-1", note, st)
			if got == nil || len(got.Locations) != 1 || got.Locations[0] != mentioned {
				t.Fatalf("midTurnNoteSourceContext(%q) = %+v, want only %+v", note, got, mentioned)
			}
		})
	}

	// Optional model/resolver absent must not panic and must not widen outside locations.
	bare := &turnCloseout{}
	if got := bare.midTurnNoteSourceContext(t.Context(), "sess-1", "Checked $scratch/report.json.", st); got != nil && len(got.Locations) != 0 {
		t.Fatalf("bare midTurnNoteSourceContext = %+v, want empty when SessionAreasFor is absent", got)
	}
}
