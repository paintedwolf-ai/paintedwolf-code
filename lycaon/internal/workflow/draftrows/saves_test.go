package draftrows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/composition"
	"github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/internal/workflow/drafts/draftstest"
)

func draftOf(id, version string) string {
	return "id: " + id + "\nversion: " + version + `
extends: plan@1.0.0
initial_posture: spec
agents:
  - { id: plan-writer, tools: profile }
  - { id: implementer, tools: profile }
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: gates_satisfied
    gates:
      - delegation_closeout_complete
      - evidence_passed:verify
`
}

// A commit saves all of its workflows or none: what keeps one of them out is
// found before the first file is written.
func TestACommitSavesAllItsWorkflowsOrNone(t *testing.T) {
	type save struct{ id, version, trigger string }
	for name, c := range map[string]struct {
		saves []save
		// since is a file that appears in the project once the rows are prepared.
		since                       string
		prepareRefused, lateRefused bool
	}{
		"two workflows":              {saves: []save{{"alpha", "1.0.0", "/alpha"}, {"beta", "1.0.0", "/beta"}}},
		"one trigger for both":       {saves: []save{{"alpha", "1.0.0", "/same"}, {"beta", "1.0.0", "/same"}}, prepareRefused: true},
		"two versions of a workflow": {saves: []save{{"alpha", "1.0.0", "/alpha"}, {"alpha", "2.0.0", "/other"}}, prepareRefused: true},
		"the second file made since": {saves: []save{{"alpha", "1.0.0", "/alpha"}, {"beta", "1.0.0", "/beta"}}, since: "beta", lateRefused: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			registry, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
			testutil.FailErr(t, "build the conditions", err)
			agents := orchestration.NewMemoryAgentRegistry()
			testutil.FailErr(t, "load the agents", orchestration.LoadRequiredAgentRegistry(context.Background(), agents))
			policy, err := composition.LoadComposePolicy()
			testutil.FailErr(t, "load the policy", err)
			store := draftstest.NewStore(t, "chat")
			service := &Saves{Persister: &composition.Persister{SessionStore: store, Registry: registry, Agents: agents, Policy: policy}, Drafts: store}
			project, commit := t.TempDir(), recordcommits.Commit{Key: recordcommits.Key{SessionID: "chat"}}
			file := func(id string) string {
				return filepath.Join(project, filepath.FromSlash(composition.ProjectWorkflowOverlayPath(id)))
			}
			requests := make([]recordrelations.WriteRequest, len(c.saves))
			for i, s := range c.saves {
				testutil.FailErr(t, "compose "+s.id, store.Upsert(ctx, "chat", []byte(draftOf(s.id, s.version)), drafts.Coordinator, nil))
				requests[i] = recordrelations.WriteRequest{
					Relation: recordrelations.WorkflowSaves, Position: i + 1, ID: s.id + s.version,
					Values: map[string]any{"workflow_id": s.id, "workflow_version": s.version, "trigger_label": s.trigger},
				}
			}
			refused := func(err error) bool {
				var refusal *recordrelations.RequestRefusedError
				return errors.As(err, &refusal) && refusal.Code == policycode.WorkflowCompositionInvalid && refusal.Position == 2
			}
			prepared, err := service.Preparer(project).Prepare(ctx, commit, requests)
			if c.prepareRefused {
				if !refused(err) {
					t.Fatalf("prepared: %v", err)
				}
				return
			}
			testutil.FailErr(t, "prepare", err)
			for i := range requests {
				requests[i].Prepared = prepared[i]
			}
			if c.since != "" {
				testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(file(c.since)), 0o750))
				testutil.FailErr(t, "write the file", os.WriteFile(file(c.since), []byte(draftOf(c.since, "0.9.0")), 0o600))
			}
			testutil.FailErr(t, "validate", service.Validate(ctx, nil, commit, recordcommits.Owed{}, requests))
			leave, err := service.Enter(ctx, commit, requests)
			if (err != nil) != c.lateRefused || err != nil && !refused(err) {
				t.Fatalf("entered: %v", err)
			}
			if leave != nil {
				defer leave()
			}
			for _, s := range c.saves {
				if raw, err := os.ReadFile(file(s.id)); s.id != c.since && !os.IsNotExist(err) || strings.Contains(string(raw), s.trigger) {
					t.Fatalf("%s is written before every file is checked: %q, %v", s.id, raw, err)
				}
			}
		})
	}
}
