package wiring

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestListForPromptMarksDeferredMetas asserts the prompt tool policy flags
// implement-profile deferred tools so the prompt loop can withhold their schemas.
func TestListForPromptMarksDeferredMetas(t *testing.T) {
	h := BuildForTest(t, WithDecider(decide.Absent{}))
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)

	policy := h.Sessions.Manager.Coordinator.Guards.Policy()
	metas, listErr := policy.ListForPrompt(ctx, sess, "implement")
	if listErr != nil {
		t.Fatalf("ListForPrompt: %v", listErr)
	}
	deferred := map[string]bool{}
	var hasRequestTools bool
	for _, meta := range metas {
		if meta.Deferred {
			deferred[meta.Name] = true
		}
		if meta.Name == "request_tools" {
			hasRequestTools = true
			if meta.Deferred {
				t.Fatal("request_tools must never be deferred")
			}
		}
	}
	for _, name := range []string{"scan_query", "page_open", "page_close", "fetch_url", "secret_generate", "handoff_reserve"} {
		if !deferred[name] {
			t.Fatalf("%s must be marked deferred for implement; deferred set = %v", name, deferred)
		}
	}
	if deferred["command"] || deferred["edit"] {
		t.Fatalf("hot tools must not be deferred: %v", deferred)
	}
	if !hasRequestTools {
		t.Fatal("request_tools missing from implement prompt surface")
	}
}
