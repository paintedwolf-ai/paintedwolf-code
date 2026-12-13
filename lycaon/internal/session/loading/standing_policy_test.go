package loading

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStandingPolicyServiceMethods(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	svc := &Service{Ledger: ledger}
	sess := &api.Session{ID: "sess-standing-1"}

	contractFor := func(name string) toolcontract.Contract {
		if c, ok := toolcontract.Lookup(name); ok {
			return c
		}
		return toolcontract.External("mcp:" + name)
	}
	reg := tools.NewDefaultRegistry()
	for _, def := range []tools.Definition{
		{
			Meta:     tools.ToolMeta{Name: "edit", Deferred: true, Description: "Edit file", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("edit"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "git_diff", Deferred: true, Description: "Git diff", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("git_diff"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "web_search", Deferred: true, Description: "Web search", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("web_search"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "Alpha", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("mcp_alpha"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
	} {
		testutil.FailErr(t, "register "+def.Meta.Name, reg.RegisterDefinition(def))
	}

	allLoadable := []string{"edit", "git_diff", "web_search", "mcp_alpha", "mcp_gone"}
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         allLoadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"edit": 0.9, "mcp_alpha": 0.8, "mcp_gone": 0.7}})

	// Warm turn 2 opens with git_diff prediction.
	ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         allLoadable,
		Boundary:         turnload.Boundary{Cache: turnload.CacheWarm},
	}, turnload.Decision{Tools: map[string]float64{"git_diff": 0.9}})

	// Mid-turn speculative addition via loading.Service MUST defer on a warm turn.
	applied, deferred := svc.ProposeSpeculativeTools(ctx, sess, map[string]float64{"web_search": 0.85})
	if len(applied) != 0 || !slices.Equal(deferred, []string{"web_search"}) {
		t.Fatalf("expected web_search deferred, got applied=%v deferred=%v", applied, deferred)
	}

	// ReconcileStandingTools withdraws unregistered mcp_gone as unavailable and
	// omits policy-revoked edit as policy_revocation, while keeping git_diff and mcp_alpha.
	permitted := []tools.ToolMeta{
		{Name: "git_diff"},
		{Name: "web_search"},
		{Name: "mcp_alpha", Source: tools.ToolSourceMCP},
	}
	withdrawn := svc.ReconcileStandingTools(ctx, sess, permitted, reg)
	if !slices.Equal(withdrawn, []string{"edit", "mcp_gone"}) {
		t.Fatalf("expected [edit mcp_gone] withdrawn, got %v", withdrawn)
	}
	active := svc.LoadedTools(sess.ID)
	if active["edit"] || active["mcp_gone"] {
		t.Fatalf("withdrawn tools still active: %v", active)
	}
	if !active["git_diff"] || !active["mcp_alpha"] {
		t.Fatalf("permitted tools should remain active: %v", active)
	}

	// Revoking still-registered non-catalog mcp_alpha from permitted MUST withdraw it
	// immediately with WithdrawalPolicyRevocation (never exempted).
	withdrawnRevokedMCP := svc.ReconcileStandingTools(ctx, sess, []tools.ToolMeta{{Name: "git_diff"}, {Name: "web_search"}}, reg)
	if !slices.Equal(withdrawnRevokedMCP, []string{"mcp_alpha"}) {
		t.Fatalf("expected still-registered revoked mcp_alpha withdrawn, got %v", withdrawnRevokedMCP)
	}
	if svc.LoadedTools(sess.ID)["mcp_alpha"] || ledger.Loadable(sess.ID, "mcp_alpha") {
		t.Fatal("revoked non-catalog mcp_alpha must be removed from standing and loadable")
	}

	// Direct WithdrawTools removes git_diff immediately.
	rem := svc.WithdrawTools(ctx, sess, []string{"git_diff"}, turnload.WithdrawalUnavailability)
	if !slices.Equal(rem, []string{"git_diff"}) {
		t.Fatalf("expected git_diff withdrawn, got %v", rem)
	}

	// RecordModelFailover opens a cold boundary and promotes deferred web_search.
	promoted := svc.RecordModelFailover(ctx, sess, "anthropic", "claude-sonnet", "openai", "gpt-5")
	if !slices.Equal(promoted, []string{"web_search"}) {
		t.Fatalf("expected web_search promoted on failover, got %v", promoted)
	}
	if !svc.LoadedTools(sess.ID)["web_search"] {
		t.Fatalf("web_search should be active after failover")
	}

	// Nil safety checks.
	var nilSvc *Service
	if a, d := nilSvc.ProposeSpeculativeTools(ctx, sess, map[string]float64{"x": 1}); a != nil || d != nil {
		t.Fatalf("nil service ProposeSpeculativeTools = %v, %v", a, d)
	}
	if w := nilSvc.WithdrawTools(ctx, sess, []string{"x"}, turnload.WithdrawalUnavailability); w != nil {
		t.Fatalf("nil service WithdrawTools = %v", w)
	}
	if w := nilSvc.ReconcileStandingTools(ctx, sess, nil, nil); w != nil {
		t.Fatalf("nil service ReconcileStandingTools = %v", w)
	}
	if p := nilSvc.RecordModelFailover(ctx, sess, "a", "m1", "b", "m2"); p != nil {
		t.Fatalf("nil service RecordModelFailover = %v", p)
	}
}
