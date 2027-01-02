package blueprints

import (
	"context"
	"errors"
	"testing"

	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	"github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type flakyScaffoldStore struct {
	runstate.ScaffoldRepository
	vars       map[string]any
	getErrOnce error
	upsertErr  error
}

func (s *flakyScaffoldStore) GetVars(context.Context, string) (map[string]any, error) {
	if s.getErrOnce != nil {
		err := s.getErrOnce
		s.getErrOnce = nil
		return nil, err
	}
	return runstate.CloneVars(s.vars), nil
}

func (s *flakyScaffoldStore) UpsertVars(_ context.Context, _ string, vars map[string]any) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	s.vars = runstate.CloneVars(vars)
	return nil
}

type recordingBlueprintCreator struct {
	workflowblueprintfiles.Creator
	resolved []string
	created  int
}

func (c *recordingBlueprintCreator) ResolveDraft(_ context.Context, _, path string) error {
	c.resolved = append(c.resolved, path)
	return nil
}

func (c *recordingBlueprintCreator) CreateBlueprint(_ context.Context, _, _, _, _ string) (string, error) {
	c.created++
	return "plans/minted.md", nil
}

func (c *recordingBlueprintCreator) RetargetToTitle(_ context.Context, _, path, _ string) (string, error) {
	return path, nil
}

func TestResolvePlanForStartPropagatesPendingLaunchReadAndWriteErrors(t *testing.T) {
	readErr := errors.New("read vars failed")
	store := &flakyScaffoldStore{
		vars:       runstate.SetPendingBlueprintLaunchPath(nil, "plans/chosen.md"),
		getErrOnce: readErr,
	}
	creator := &recordingBlueprintCreator{}
	svc := &Service{
		Creator:  creator,
		Scaffold: &inputs.Scaffold{Store: store},
	}

	// First start fails on read: no new plan is created and the chosen plan stays pending.
	if got, err := svc.ResolvePlanForStart(t.Context(), api.StartWorkflowRunRequest{}, "proj-1", "", "plan", "sess-1", ""); !errors.Is(err, readErr) || got != "" {
		t.Fatalf("first ResolvePlanForStart = (%q, %v), want (\"\", %v)", got, err, readErr)
	}
	if creator.created != 0 {
		t.Fatalf("CreateBlueprint called %d times on read error, want 0", creator.created)
	}

	// Repeated start succeeds and uses the chosen plan.
	got, err := svc.ResolvePlanForStart(t.Context(), api.StartWorkflowRunRequest{}, "proj-1", "", "plan", "sess-1", "")
	if err != nil || got != "plans/chosen.md" {
		t.Fatalf("retry ResolvePlanForStart = (%q, %v), want (\"plans/chosen.md\", nil)", got, err)
	}
	if creator.created != 0 || len(creator.resolved) != 1 || creator.resolved[0] != "plans/chosen.md" {
		t.Fatalf("creator state: created=%d resolved=%v", creator.created, creator.resolved)
	}

	// Write failure on consuming the pending plan propagates the store error.
	writeErr := errors.New("upsert vars failed")
	store.vars = runstate.SetPendingBlueprintLaunchPath(nil, "plans/chosen-2.md")
	store.upsertErr = writeErr
	if err := svc.ConsumePendingPlanForStart(t.Context(), "sess-1", "plans/chosen-2.md"); !errors.Is(err, writeErr) {
		t.Fatalf("ConsumePendingPlanForStart on write error = %v, want %v", err, writeErr)
	}
	if creator.created != 0 || len(creator.resolved) != 1 {
		t.Fatalf("unexpected creator calls after consume write error: created=%d resolved=%v", creator.created, creator.resolved)
	}
}
