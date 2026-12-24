package workflow

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

type unreadManifestRuns struct {
	runstate.RunsRepository
	err error
}

func (r unreadManifestRuns) RunManifest(context.Context, string) (string, error) { return "", r.err }

// A workflow's roster is known or it is an error; it never becomes the roster
// of a session without a workflow.
func TestWorkflowRosterIsNotReplacedWhileItIsUnread(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := obligationTestManifest()
	manifest.AllowedAgents = []string{"code-reviewer"}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": manifest})
	wireTestObligation(t, mgr, &stubWorkflowObligation{})
	_, err := startRun(t.Context(), mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)

	got, err := mgr.Policy.AllowedAgents(t.Context(), "sess-1")
	testutil.FailErr(t, "read roster", err)
	if !slices.Equal(got, manifest.AllowedAgents) {
		t.Fatalf("roster = %v", got)
	}
	unread := errors.New("store cannot be read")
	mgr.Resolver.Runs = unreadManifestRuns{RunsRepository: mgr.Store.Runs, err: unread}
	if got, err := mgr.Policy.AllowedAgents(t.Context(), "sess-1"); !errors.Is(err, unread) || got != nil {
		t.Fatalf("unread roster = %v, %v", got, err)
	}
}
