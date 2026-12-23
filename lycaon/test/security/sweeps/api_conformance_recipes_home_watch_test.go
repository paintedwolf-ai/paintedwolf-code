package sweeps

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
)

var homeWatchRecipes = map[string]successRecipe{
	"prepareHomeStart":            {prepare: homePrepare},
	"reserveHomeStart":            {prepare: homeReserve},
	"getHomeStart":                {prepare: homeGet},
	"reissueHomeStartFirstPrompt": {prepare: homeReissue},
	"createStandingWatch":         {prepare: watchCreate},
	"getProjectWatch":             {prepare: watchStanding("browse")},
	"listWatchRuns":               {prepare: watchStanding("browse"), seed: watchSeedRuns},
	"deleteStandingWatch":         {prepare: watchStanding("delete")},
	"runStandingWatchNow":         {prepare: watchStanding("run")},
	"updateStandingWatch":         {prepare: watchStanding("update")},
	"pauseStandingWatch":          {prepare: watchStanding("pause")},
	"resumeStandingWatch":         {prepare: watchStanding("resume")},
	"getWatch":                    {prepare: watchAgent("browse")},
	"cancelWatch":                 {prepare: watchAgent("cancel")},
	"updateWatchDelivery":         {prepare: watchAgent("delivery")},
	"keepWatch":                   {prepare: watchAgent("keep")},
}

func homePrepare(_ context.Context, _ *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	// This request stays open for the lifetime of a Home view.
	input := sessionJSON(nil, wire.HomeStartChoices{})
	input.disconnectAfterBody = true
	return input, nil
}

func homeReserve(_ context.Context, _ *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	return sessionJSON(map[string]string{"launch_id": uuid.NewString()}, wire.ReserveHomeStartRequest{}), nil
}

func homeGet(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	launchID, err := sessionOnce(s, "home-launch", func() (string, error) {
		input, _ := homeReserve(ctx, s, nil)
		_, err := s.prerequisite(ctx, "reserveHomeStart", input)
		return input.params["launch_id"], err
	})
	return successInputs{params: map[string]string{"launch_id": launchID}}, err
}

func homeReissue(ctx context.Context, s *conformanceSweep, op *conformanceOp) (successInputs, error) {
	input, err := homeGet(ctx, s, op)
	if err != nil {
		return successInputs{}, err
	}
	if err := sessionSettle(ctx, s); err != nil {
		return successInputs{}, err
	}
	launch, err := s.prerequisite(ctx, "getHomeStart", input)
	if err != nil {
		return successInputs{}, err
	}
	prompt, _ := launch["first_prompt"].(map[string]any)
	return sessionJSON(input.params, wire.ReissueHomeStartFirstPromptRequest{
		ExpectedRevision:       sessionInt(launch, "revision"),
		OperationID:            sessionString(prompt, "operation_id"),
		ReplacementOperationID: uuid.NewString(),
	}), nil
}

func watchModel(ctx context.Context, s *conformanceSweep) (string, error) {
	return hostRecipeOnce(s, "standing-watch-model", func() (string, error) {
		fields, err := hostRecipeProviderFields(s, false)
		if err != nil {
			return "", err
		}
		const model = "conformance-model"
		supported := wire.ProviderCapabilityEvidence{State: "supported"}
		unknown := wire.ProviderCapabilityEvidence{State: "unknown"}
		fields["models"] = []wire.ProviderModelConfig{{ID: model, Capabilities: &wire.ProviderModelCapabilities{
			Chat: supported, Tools: supported, Streaming: unknown, Vision: unknown, Reasoning: unknown, StructuredOutput: unknown, PromptCaching: unknown,
		}}}
		_, err = s.prerequisite(ctx, "createProvider", successInputs{fields: fields})
		return fields["id"].(string) + ":" + model, err
	})
}

func watchCreate(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	model, err := watchModel(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	return sessionJSON(map[string]string{"id": s.fixture.project.ID}, wire.CreateStandingWatchRequest{
		Name: "Conformance timer " + uuid.NewString()[:8], Prompt: "Summarize fixture progress.", TimeZone: "UTC",
		Conditions: []wire.WatchCondition{{Kind: "timer", EveryMinutes: new(int64(1440))}},
		ModelID:    &model, AllowUnpriced: true,
	}), nil
}

func watchStanding(purpose string) func(context.Context, *conformanceSweep, *conformanceOp) (successInputs, error) {
	return func(ctx context.Context, s *conformanceSweep, op *conformanceOp) (successInputs, error) {
		created, err := sessionOnce(s, "standing-watch:"+purpose, func() (map[string]any, error) {
			input, err := watchCreate(ctx, s, op)
			if err != nil {
				return nil, err
			}
			initial, err := s.prerequisite(ctx, "createStandingWatch", input)
			if err != nil || purpose != "resume" {
				return initial, err
			}
			params := watchStandingParams(s, initial)
			return s.prerequisite(ctx, "pauseStandingWatch", sessionJSON(params, wire.StandingWatchRevisionRequest{
				Revision: int(sessionInt(initial, "revision")),
			}))
		})
		if err != nil {
			return successInputs{}, err
		}
		params := watchStandingParams(s, created)
		revision := int(sessionInt(created, "revision"))
		switch purpose {
		case "update":
			name := "Updated conformance timer"
			return sessionJSON(params, wire.UpdateStandingWatchRequest{Revision: revision, Name: &name}), nil
		case "delete":
			return successInputs{params: params, query: map[string]string{"revision": fmt.Sprint(revision)}}, nil
		case "pause", "resume", "run":
			return sessionJSON(params, wire.StandingWatchRevisionRequest{Revision: revision}), nil
		default:
			return successInputs{params: params}, nil
		}
	}
}

func watchStandingParams(s *conformanceSweep, row map[string]any) map[string]string {
	return map[string]string{"id": s.fixture.project.ID, "watch_id": sessionString(row, "watch_id")}
}

func watchSeedRuns(ctx context.Context, s *conformanceSweep) error {
	op := s.op("listWatchRuns")
	input, err := watchStanding("browse")(ctx, s, op)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	// Settled fixtures let the paging walk use distinct rows without scheduling model turns.
	for index := range 2 {
		runID := uuid.NewString()
		at := now.Add(-time.Duration(index+1) * time.Minute).Format(time.RFC3339Nano)
		_, err := s.host.DB.ExecContext(ctx, `
			INSERT INTO watch_runs (run_id, watch_id, project_id, run_key, status, scheduled_for, created_at, ended_at)
			VALUES (?, ?, ?, ?, 'completed', ?, ?, ?)
		`, runID, input.params["watch_id"], input.params["id"], "fixture:"+runID, at, at, at)
		if err != nil {
			return fmt.Errorf("seed standing watch run: %w", err)
		}
	}
	return nil
}

func watchAgent(purpose string) func(context.Context, *conformanceSweep, *conformanceOp) (successInputs, error) {
	return func(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
		params, err := sessionOnce(s, "agent-watch:"+purpose, func() (map[string]string, error) {
			session := security.CreateSessionForProjectHTTP(s.fixture.t, s.host.Server, s.fixture.project.ID, wire.SessionPostureBuild)
			condition := map[string]any{"kind": "timer", "delay_ms": 900_000}
			// A repeating timer is collect-only. Exercise a real delivery change on a one-shot timer.
			args := map[string]any{"delivery": "collect", "repeat": purpose != "delivery"}
			if purpose == "keep" {
				condition = map[string]any{"kind": "timer", "calendar": map[string]any{
					"days": []any{"weekdays"}, "times": []any{"09:00"},
				}}
				args["standing"] = map[string]any{"name": "Kept conformance timer", "prompt": "Review fixture progress."}
			}
			args["conditions"] = []any{condition}
			raw, err := s.host.ToolRegistry.Run(ctx, "watch", args, tools.ToolContext{
				Identity: tools.InvocationIdentity{
					ProjectID: s.fixture.project.ID, SessionID: session.ID,
					ToolCallID: uuid.NewString(), Agent: toolcontract.CoordinatorProfileID,
				},
			})
			if err != nil {
				return nil, err
			}
			var receipt struct {
				Handle string `json:"handle"`
			}
			if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
				return nil, err
			}
			if receipt.Handle == "" {
				return nil, fmt.Errorf("watch registration returned no handle")
			}
			return map[string]string{"id": session.ID, "watch_handle": receipt.Handle}, nil
		})
		if err != nil {
			return successInputs{}, err
		}
		switch purpose {
		case "keep":
			model, err := watchModel(ctx, s)
			if err != nil {
				return successInputs{}, err
			}
			return sessionJSON(params, wire.KeepWatchRequest{ModelID: &model, AllowUnpriced: new(true)}), nil
		case "delivery":
			return sessionJSON(params, wire.UpdateWatchDeliveryRequest{Delivery: "wake"}), nil
		default:
			return successInputs{params: params}, nil
		}
	}
}
