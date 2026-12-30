package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"testing"
)

// The composed host policy prunes wait's condition vocabulary to the
// profile's closed set, so the schema never offers conditions it refuses.
func TestComposedPolicyPrunesWaitConditionsToTheProfile(t *testing.T) {
	h := BuildForTest(t)
	ctx := context.Background()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)
	prof, err := h.AgentRegistry.Get("implementer")
	testutil.FailErr(t, "agents.Get", err)
	listed, err := h.Sessions.Manager.Coordinator.Guards.Policy().ListForPrompt(ctx, sess, prof.ToolProfile)
	testutil.FailErr(t, "list tools", err)
	for _, meta := range listed {
		if meta.Name != "wait" {
			continue
		}
		properties, _ := meta.ArgsSchema["properties"].(map[string]any)
		conditions, _ := properties["conditions"].(map[string]any)
		items, _ := conditions["items"].(map[string]any)
		itemProperties, _ := items["properties"].(map[string]any)
		kind, _ := itemProperties["kind"].(map[string]any)
		profiles, err := sandbox.LoadToolProfiles()
		testutil.FailErr(t, "load tool profiles", err)
		var want []string
		for _, declared := range profiles {
			if declared.ID == prof.ToolProfile {
				want = declared.WaitConditions
			}
		}
		if got := fmt.Sprint(kind["enum"]); len(want) == 0 || got != fmt.Sprint(want) {
			t.Fatalf("wait conditions = %s, want those profile %s declares: %v", got, prof.ToolProfile, want)
		}
		return
	}
	t.Fatal("implementer schema lacks wait")
}

func securityCoverageFixture(t *testing.T, h *Harness, ctx context.Context, runID string) string {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "load coverage run", err)
	manifest, err := h.Workflows.Manager.Resolver.ForRunID(ctx, runID)
	testutil.FailErr(t, "load coverage manifest", err)
	facts, err := h.Workflows.Manager.Coverage.CoverageFacts(ctx, run, manifest)
	testutil.FailErr(t, "load coverage facts", err)
	review := coverageReviewFixture(facts)
	raw, err := json.Marshal(review)
	testutil.FailErr(t, "marshal coverage review", err)
	return string(raw)
}
