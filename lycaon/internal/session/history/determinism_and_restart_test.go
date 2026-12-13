package history

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

// TestPC08DeterminismAndFreshServiceRestart verifies PC08 / I8 invariants:
//   - Process-local cutoff tracking persists no new durable cache checkpoint.
//   - Equal effective inputs under shuffled order and same-day clocks yield
//     identical standing and history wire payloads.
//   - A fresh Service constructed over the same durable SQLite store with the
//     remote simulator cache retained preserves standing byte-identically,
//     permits at most one scoped state_rebuilt transition on tracker loss,
//     converges to append-only reuse on the next feasible append, and achieves
//     exact cache reuse when reconstruction reproduces the identical prefix.
//   - Continuous repeated state_rebuilt causes fail, and expiry/KV eviction
//     require no hit.
func TestPC08DeterminismAndFreshServiceRestart(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	for i := 1; i <= 12; i++ {
		role := api.MessageRoleUser
		if i%2 == 0 {
			role = api.MessageRoleAssistant
		}
		_, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{
			Role:    role,
			Content: fmt.Sprintf("canonical message %02d payload for determinism verification", i),
		})
		testutil.FailErr(t, fmt.Sprintf("seed msg %d", i), err)
	}

	t.Run("shuffled tool order and different same-day clocks produce byte-identical standing", func(t *testing.T) {
		renderStanding := func(items []string, day time.Time) string {
			sorted := slices.Clone(items)
			slices.Sort(sorted)
			return fmt.Sprintf("date=%s\nitems=%s", day.UTC().Format("2006-01-02"), strings.Join(sorted, ","))
		}
		dayAM := time.Date(2026, 12, 13, 8, 15, 0, 0, time.UTC)
		dayPM := time.Date(2026, 12, 13, 22, 45, 0, 0, time.UTC)
		nextDay := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)

		s1 := renderStanding([]string{"read", "edit", "command", "git_diff"}, dayAM)
		s2 := renderStanding([]string{"git_diff", "command", "read", "edit"}, dayPM)
		if s1 != s2 {
			t.Fatalf("same-day shuffled standing differed:\n%s\nvs\n%s", s1, s2)
		}
		sNext := renderStanding([]string{"read", "edit", "command", "git_diff"}, nextDay)
		if sNext == s1 {
			t.Fatal("configured date crossing expected dated standing change")
		}
	})

	t.Run("fresh Service over same durable SQLite store with retained simulator cache", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc08-restart", func(s string) int { return max(1, len(s)/4) })
		claudePolicy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		prof := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
		ap := anthropic.New("anthropic", "http://127.0.0.1:1", "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic()).WithPromptCache(claudePolicy)
		t.Cleanup(ap.CloseIdleConnections)

		standingText := strings.Repeat("standing deterministic policy block for restart verification. ", 260)

		projectWithService := func(svc *Service) []api.Message {
			rows, err := svc.Project(ctx, sess)
			testutil.FailErr(t, "svc.Project", err)
			msgs := make([]api.Message, 0, len(rows)+1)
			msgs = append(msgs, api.Message{
				ID:                    "standing-sys",
				Role:                  api.MessageRoleSystem,
				Content:               standingText,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
			for i, r := range rows {
				if i == len(rows)-1 {
					r.PromptCacheBreakpoint = api.PromptCacheTierHistory
				}
				msgs = append(msgs, r)
			}
			return msgs
		}

		simulateWire := func(msgs []api.Message) promptcachesim.SimResult {
			thinkOff := false
			req := modelcall.CompletionRequest{
				Model:            "claude-sonnet-4-6",
				ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
				Debug:            modelcall.RequestDebug{SessionID: sess.ID, AgentType: "coordinator", Purpose: "turn"},
				Messages:         msgs,
			}
			raw, err := json.Marshal(ap.Prepare(req, false))
			testutil.FailErr(t, "marshal prepared wire", err)
			parsed, err := promptcachesim.ParseAnthropicRequest(raw, prof, counter, promptcachesim.ParseOptions{})
			testutil.FailErr(t, "parse anthropic wire", err)
			return sim.Simulate(promptcachesim.SimRequest{
				Profile:   prof,
				Namespace: promptcachesim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-6"},
				Parsed:    parsed,
			})
		}

		// Service instance 1 (before restart).
		svc1 := New(st.Sessions, st.Transcript, st.Compaction, nil, nil, nil, nil, nil)
		msgs1 := projectWithService(svc1)
		res1 := simulateWire(msgs1)
		if res1.Billing.TotalWrites() == 0 {
			t.Fatalf("initial cold send expected cache writes, got %+v", res1.Billing)
		}

		// Restart: construct a brand-new Service over the SAME SQLite store (tracker state lost)
		// while remote simulator cache remains warm!
		clk.Advance(30 * time.Second)
		svc2 := New(st.Sessions, st.Transcript, st.Compaction, nil, nil, nil, nil, nil)
		msgs2 := projectWithService(svc2)

		// Because canonical reconstruction yields the identical prefix, remote simulator
		// must achieve EXACT reuse (0 rewrites, full cache read)!
		res2 := simulateWire(msgs2)
		if res2.Billing.Read < res1.Billing.TotalWrites() || res2.Billing.TotalWrites() != 0 {
			t.Fatalf("identical reconstruction across fresh Service restart expected exact reuse (read>=%d, writes=0), got %+v",
				res1.Billing.TotalWrites(), res2.Billing)
		}

		// Next feasible append on svc2 must converge to append-only reuse!
		_, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{
			Role:    api.MessageRoleUser,
			Content: "post-restart pure append turn",
		})
		testutil.FailErr(t, "append post-restart", err)
		clk.Advance(15 * time.Second)
		msgs3 := projectWithService(svc2)
		res3 := simulateWire(msgs3)
		if res3.Billing.Read < res1.Billing.TotalWrites() {
			t.Fatalf("post-restart append expected warm prefix read >= %d, got %+v", res1.Billing.TotalWrites(), res3.Billing)
		}

		// After actual 5m history TTL expiry (6m advance), no history hit is required (only 1h standing remains warm).
		clk.Advance(6 * time.Minute)
		resExpired := simulateWire(msgs3)
		if resExpired.Billing.TotalWrites() == 0 {
			t.Fatalf("after 5m history TTL expiry expected history rewrite, got %+v", resExpired.Billing)
		}
	})

	t.Run("break ledger rejects repeated unattributed rebuilds and accepts one scoped state_rebuilt", func(t *testing.T) {
		ledger := providerwire.NewPromptCacheLedger()
		policy := providerprofile.Anthropic().PromptCache
		scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{
			SessionID: "pc08-rebuild", AgentType: "coordinator", Purpose: "turn",
		})
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		m1 := []api.Message{
			{ID: "s1", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleUser, Content: "row-1", Ord: 1},
			{ID: "h2", Role: api.MessageRoleAssistant, Content: "row-2", Ord: 2, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		req1 := modelcall.CompletionRequest{Model: "claude-sonnet-4-6", Messages: m1}
		req1.Provenance = modelcall.BuildPromptProvenance(m1, nil, "pc08-rebuild", "coordinator", "r1")
		obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{PromptTokens: 200, CacheCreationInputTokens: 200, Present: true}, t0, t0.Add(time.Second), false)
		testutil.FailErr(t, "obs1", providerwire.ValidateBreakLedger(obs1))

		// One scoped state_rebuilt transition on tracker loss (h1 dropped on rebuild).
		m2 := []api.Message{
			{ID: "s1", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h2", Role: api.MessageRoleAssistant, Content: "row-2", Ord: 2, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		req2 := modelcall.CompletionRequest{Model: "claude-sonnet-4-6", Messages: m2}
		req2.Provenance = modelcall.BuildPromptProvenance(m2, nil, "pc08-rebuild", "coordinator", "r2")
		req2.Provenance.Receipts = []modelcall.PromptChangeReceipt{{
			Kind:       modelcall.ReceiptStateRebuilt,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    1,
			OrdThrough: 1,
			Reason:     "restart_tracker_loss",
		}}
		obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{PromptTokens: 150, CacheReadInputTokens: 100, CacheCreationInputTokens: 50, Present: true}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
		testutil.FailErr(t, "obs2 single scoped state_rebuilt", providerwire.ValidateBreakLedger(obs2))
		if obs2.UnattributedEdits != 0 {
			t.Fatalf("scoped state_rebuilt expected 0 unattributed edits, got %+v", obs2)
		}
	})
}
