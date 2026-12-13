package promptloop

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettleAssistantStreamTurnRetainsSessionAreaAddressesAndDropsToolOnlyMentions(t *testing.T) {
	areas := projectroot.SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq",
		Output:  "/Users/me/.config/paintedwolf-dev/output/u7jt4kczqq",
	}
	dashTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq/dashboard.json",
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-dash",
	}
	outTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "Users/me/.config/paintedwolf-dev/output/u7jt4kczqq/prog.stdout",
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-out",
	}
	toolOnlyTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq/tool-only.json",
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
