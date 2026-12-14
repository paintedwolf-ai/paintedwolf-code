package policyindex

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPolicyIndexNonBlockingAndConservativePrefixPromotion(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "ROOT_POLICY_MUST_LOAD")
	writePolicy(t, root.Path, ".paintedwolf/AGENTS.md", "OVERLAY_POLICY_MUST_LOAD")
	writePolicy(t, root.Path, "sub/AGENTS.md", "NESTED_POLICY_MUST_LOAD")
	m.SetRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var walkCount atomic.Int32
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		if walkCount.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
	})

	// Foreground Index() must return immediately without blocking on recursive listing.
	if _, ok := m.Index(t.Context(), sess); ok {
		t.Fatal("pending index unexpectedly returned ok=true")
	}
	testutil.AwaitClosed(t, "background index warm started", entered)

	// ResolveCurrent() must resolve mandatory active-root + observed chains directly
	// while the global recursive listing is still held, and conservatively set
	// ActiveRootHasNested=true while pending.
	history := []api.Message{
		{Role: api.MessageRoleUser, ID: "u1", Content: "edit sub/file.go"},
		{
			Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: sess.ProjectID, RootID: root.ID, Path: "sub/file.go", EntryKind: api.NavigationEntryKindFile}}},
			ToolResult:    &api.ToolResult{Tool: "read", ToolCallID: "c1", Invocation: &api.InvocationReceipt{Tool: "read", ToolCallID: "c1"}},
		},
	}
	delivery, err := m.ResolveCurrent(t.Context(), sess, history)
	testutil.FailErr(t, "ResolveCurrent while global listing held", err)
	if !delivery.ActiveRootHasNested {
		t.Fatal("pending nested policy index must conservatively set ActiveRootHasNested=true")
	}
	if len(delivery.Messages) < 3 {
		t.Fatalf("expected root, nested, and overlay policies, got %d messages", len(delivery.Messages))
	}

	// Release the background listing and verify Warm + Index now publish and
	// update ActiveRootHasNested to false (since the lister returned root-only).
	releaseOnce()
	m.Warm(t.Context(), sess)
	if _, ok := m.Index(t.Context(), sess); !ok {
		t.Fatal("expected published index after background warm completed")
	}
	deliveryAfter, err := m.ResolveCurrent(t.Context(), sess, history)
	testutil.FailErr(t, "ResolveCurrent after index published", err)
	if deliveryAfter.ActiveRootHasNested {
		t.Fatal("published root-only index should allow stable-prefix promotion (ActiveRootHasNested=false)")
	}
}

func TestPolicyIndexForgetRetiresSupersededBuildAndBlocksLatePublish(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	entered := make(chan struct{})
	canceled := make(chan struct{})
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		// Even if a walker returns non-empty results ignoring ctx.Err, late publish must be blocked.
		return []governance.ResolvedAgentsMD{{Path: "STALE_AGENTS.md"}}, nil
	})

	m.scheduleWarm(t.Context(), sess.ID, roots.roots[0].Path)
	testutil.AwaitClosed(t, "superseded build entered", entered)

	m.Forget(sess.ID)
	testutil.AwaitClosed(t, "superseded build canceled at boundary", canceled)
	m.Close()

	if _, ok := m.publishedState(sess.ID, roots.roots[0].Path); ok {
		t.Fatal("superseded build published late into retired session generation")
	}
}
