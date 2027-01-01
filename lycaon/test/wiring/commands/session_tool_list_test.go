package commands

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

type observedListingBoundary struct {
	*sandbox.Boundary
	checks map[string]int
}

func (b *observedListingBoundary) AssertToolAllowed(ctx context.Context, profile, tool string, access sandbox.ToolAccess) error {
	b.checks[tool]++
	return b.Boundary.AssertToolAllowed(ctx, profile, tool, access)
}

type listingFixture struct {
	host                      *programHost
	boundary                  *observedListingBoundary
	metadata                  *toolexecution.Metadata
	policy                    *toolexecution.ApprovalPolicyEngine
	engine                    toolpolicy.Engine
	profileCalls, schemaCalls int
}

func newListingFixture(t *testing.T, host *programHost, sessionID string) *listingFixture {
	t.Helper()
	mgr := host.h.Sessions.Manager
	catalog := mgr.Catalog.ViewForSessionID(t.Context(), sessionID)
	if catalog == nil {
		t.Fatal("session catalog unavailable")
	}
	boundary := &observedListingBoundary{Boundary: sandbox.NewBoundary(sandbox.Config{}, catalog.ToolProfiles), checks: map[string]int{}}
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), host.h.Server.Admin.Capabilities.Access.Gate)
	metadata := toolexecution.NewExecutor(policy, host.h.ToolRegistry, toolprofiles.DefaultToolProfileID).Metadata
	deps := mgr.Coordinator.Guards.PolicyDependencies()
	deps.ToolLister = metadata
	f := &listingFixture{host: host, boundary: boundary, metadata: metadata, policy: policy, engine: toolpolicy.NewEngine(deps)}
	boundary.SetProfileSource(func(ctx context.Context, id string) []sandbox.ToolProfile {
		f.profileCalls++
		view := mgr.Catalog.ViewForSessionID(ctx, id)
		if view == nil {
			return nil
		}
		return mgr.Profiles.ConstrainCommandProfiles(ctx, id, view.ToolProfiles)
	})
	metadata.SetToolSchemaSource(func(ctx context.Context, id string) *toolschema.Config {
		f.schemaCalls++
		view := mgr.Catalog.ViewForSessionID(ctx, id)
		if view == nil {
			return nil
		}
		return view.ToolSchemas
	})
	return f
}

// Compare against the per-tool resolver on the same real registry and session.
func (f *listingFixture) compare(t *testing.T, ctx context.Context, sess *api.Session, profile string) []tools.ToolMeta {
	t.Helper()
	f.metadata.SetListingProfile(nil)
	f.profileCalls = 0
	before, err := f.engine.ListForPrompt(ctx, sess, profile)
	testutil.FailErr(t, "list tools", err)
	unpinnedCalls := f.profileCalls
	if unpinnedCalls < len(f.host.h.ToolRegistry.List()) {
		t.Fatalf("baseline read the profile %d times for %d tools", unpinnedCalls, len(f.host.h.ToolRegistry.List()))
	}
	previousChecks := f.boundary.checks
	f.boundary.checks = map[string]int{}
	f.profileCalls, f.schemaCalls = 0, 0
	f.metadata.SetListingProfile(f.boundary.WithListingProfile)
	after, err := f.engine.ListForPrompt(ctx, sess, profile)
	testutil.FailErr(t, "list tools", err)
	if f.profileCalls != 1 || f.schemaCalls != 0 {
		t.Fatalf("listing read profile %d times and schema %d times", f.profileCalls, f.schemaCalls)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("ordered tool metadata changed for mode %s profile %s", sess.Mode, profile)
	}
	for _, m := range f.host.h.ToolRegistry.List() {
		if f.boundary.checks[m.Name] == 0 || previousChecks[m.Name] != f.boundary.checks[m.Name] {
			t.Fatalf("tool %s had %d permission checks before and %d after", m.Name, previousChecks[m.Name], f.boundary.checks[m.Name])
		}
	}
	f.boundary.checks = map[string]int{}
	return after
}

func TestSessionToolListProfileSnapshot(t *testing.T) {
	h := newProgramHost(t)
	testutil.FailErr(t, "allow idle sleep", h.h.Server.Admin.Settings.Service.Power.PutKeepAwakeWhileWorking(false))
	dir := t.TempDir()
	mgr := h.h.Sessions.Manager
	ctx := t.Context()
	sess, err := h.h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: new(api.SessionModeAsk)}, dir)
	testutil.FailErr(t, "create Ask session", err)
	h.models.use(sess.ID, programModel(map[string]any{"command": "echo fresh"}))
	s := &commandProgramSession{h: h.h, dir: dir, project: sess.ProjectID, session: sess.ID}
	f := newListingFixture(t, h, s.session)
	ask := f.compare(t, ctx, sess, "coordinator")

	// The command invocation gets a separate snapshot from either neighboring list.
	f.profileCalls = 0
	invokeCtx := sandbox.WithSessionID(ctx, s.session)
	frozen, _, err := f.policy.FreezeCommandProfile(invokeCtx, "coordinator")
	testutil.FailErr(t, "pin invocation profile", err)
	testutil.FailErr(t, "evaluate pinned command", f.boundary.AssertToolAllowed(frozen, "coordinator", "command", sandbox.ToolAccessProfile))
	if f.profileCalls != 1 {
		t.Fatalf("invocation read profile %d times", f.profileCalls)
	}
	f.boundary.checks = map[string]int{}
	testutil.FailErr(t, "run command between the two listings", s.prompt(ctx))
	if out := s.outcome(t, "program-1"); out.Status != 0 || strings.TrimSpace(out.Stdout) != "fresh" {
		t.Fatalf("interleaved echo gave status %d with expected output %t", out.Status, strings.TrimSpace(out.Stdout) == "fresh")
	}

	sess, err = mgr.Chats.SetMode(ctx, s.session, api.SessionModeAgent)
	testutil.FailErr(t, "upgrade session mode", err)
	agent := f.compare(t, ctx, sess, "coordinator")
	if reflect.DeepEqual(ask, agent) {
		t.Fatal("mode change did not change the prompt list")
	}

	t.Run("alternate profile", func(t *testing.T) { f.compare(t, ctx, sess, "implement") })
	t.Run("unknown profile", func(t *testing.T) {
		if got := f.compare(t, ctx, sess, "unknown-test-profile"); len(got) != 0 {
			t.Fatalf("unknown profile offered %d tools", len(got))
		}
	})
	t.Run("attached root", func(t *testing.T) {
		roots := mgr.Coordinator.Guards.PolicyDependencies().ProjectRootCount
		before, err := roots(ctx, sess)
		testutil.FailErr(t, "initial root count", err)
		testdbseed.InsertProjectRoot(t, h.h.DB, s.project, t.TempDir())
		got, err := roots(ctx, sess)
		testutil.FailErr(t, "updated root count", err)
		if got != before+1 {
			t.Fatalf("attached root count %d, previously %d", got, before)
		}
		f.compare(t, ctx, sess, "coordinator")
	})
	t.Run("project settings", func(t *testing.T) {
		f.compareProjectRules(t, sess, dir)
	})
}

func (f *listingFixture) compareProjectRules(t *testing.T, sess *api.Session, dir string) {
	t.Helper()
	const tool = "answer_decision"
	meta, ok := f.host.h.ToolRegistry.Meta(tool)
	if !ok {
		t.Fatalf("missing registered tool %s", tool)
	}
	ctx := t.Context()
	invokeCtx := sandbox.WithSessionID(ctx, sess.ID)
	eval := platform.PolicyContext{ProfileID: "coordinator", ToolName: tool, ToolAccess: sandbox.ToolAccessProfile,
		ApprovalCategory: meta.ApprovalCategory, ApprovalSubject: meta.ApprovalSubject,
		ProjectID: sess.ProjectID, ProjectDir: dir, SessionID: sess.ID}
	for _, tc := range []struct {
		name             string
		effect           settings.ApprovalEffect
		allow, ask, deny bool
	}{
		{name: "default allow", allow: true},
		{name: "ask", effect: settings.ApprovalEffectAsk, ask: true},
		{name: "deny", effect: settings.ApprovalEffectDeny, deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := settings.ApprovalConfig{Posture: gate.DefaultPosture}
			if tc.effect != "" {
				cfg.Rules = []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: tool, Effect: tc.effect}}
			}
			testutil.FailErr(t, "set project approval rule", f.host.h.Server.Admin.Settings.Service.Approvals.PutProject(dir, cfg))
			before, err := f.policy.Evaluate(invokeCtx, eval)
			testutil.FailErr(t, "evaluate tool before list", err)
			f.boundary.checks = map[string]int{}
			f.compare(t, ctx, sess, "coordinator")
			after, err := f.policy.Evaluate(invokeCtx, eval)
			testutil.FailErr(t, "evaluate tool after list", err)
			for _, decision := range []*platform.PolicyDecision{before, after} {
				if decision.Allowed != tc.allow || decision.RequiresApproval != tc.ask || decision.Blocked != tc.deny {
					t.Fatalf("tool %s gave allow=%t ask=%t deny=%t for the %s project policy", tool, decision.Allowed, decision.RequiresApproval, decision.Blocked, tc.name)
				}
			}
		})
	}
}
