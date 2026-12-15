package loading

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDispatchRecordsWithdrawalsAndRouteChanges(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	repo := &decisionReceiptStore{}
	svc := &Service{Ledger: ledger, sessionStore: repo, turnStore: repo, compactionStore: repo}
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

	alpha, _ := reg.Definition("mcp_alpha")
	opening := turnload.TurnOpening{
		OpeningMessageID: "opening",
		Loadable:         []string{"edit", "git_diff", "web_search", "mcp_alpha", "mcp_gone"},
		Identities:       map[string]string{"mcp_alpha": ToolIdentity(alpha.Meta), "mcp_gone": "mcp:gone"},
	}
	ledger.BeginTurn(sess.ID, opening, turnload.Decision{Tools: map[string]float64{"edit": .9, "mcp_gone": .9}})
	ledger.Activate(sess.ID, []string{"mcp_alpha", "git_diff"}, "inspect")
	permitted := []tools.ToolMeta{{Name: "git_diff"}, {Name: "web_search"}, alpha.Meta}
	for range 2 {
		svc.ReconcileStandingTools(ctx, sess, permitted, reg)
	}
	ledger.Activate(sess.ID, []string{"edit", "mcp_gone"}, "retry")
	if active := svc.LoadedTools(sess.ID); len(active) != 2 || !active["git_diff"] || !active["mcp_alpha"] {
		t.Fatalf("unexpected standing grants after withdrawals: %v", active)
	}
	svc.RecordModelFailover(ctx, sess, "provider", "first", "backup", "second")
	reasons := []string{string(turnload.WithdrawalUnavailability), string(turnload.WithdrawalPolicyRevocation), string(turnload.ColdModelChanged)}
	if len(repo.receipts) != len(reasons) {
		t.Fatalf("receipts: %+v", repo.receipts)
	}
	for i, r := range repo.receipts {
		if r.Trigger != store.TurnLoadTriggerVisibility || r.OpeningMessageID != opening.OpeningMessageID || r.Reason != reasons[i] {
			t.Fatalf("incorrect visibility receipt: %+v", r)
		}
	}
	route := repo.receipts[2]
	var change map[string]string
	testutil.FailErr(t, "route", json.Unmarshal([]byte(route.Decisions), &change))
	if change["from_provider"] != "provider" || change["from_model"] != "first" || change["to_provider"] != "backup" || change["to_model"] != "second" {
		t.Fatalf("route: %v", change)
	}
	var standing turnload.Standing
	testutil.FailErr(t, "standing", json.Unmarshal([]byte(route.Standing), &standing))
	restarted := turnload.NewLedger()
	restarted.Restore(sess.ID, standing, nil)
	restarted.ReconcileCatalog(sess.ID, opening.OpeningMessageID, opening.Surface(), "")
	if active := restarted.Active(sess.ID); len(active) != 2 || !active["git_diff"] || !active["mcp_alpha"] {
		t.Fatalf("restart lost or resurrected grants: %v", active)
	}
}
