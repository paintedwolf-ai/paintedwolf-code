package history

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type observedNotice struct {
	sourceID string
	from     int64
	through  int64
	digest   [sha256.Size]byte
}

func extractObservedNotices(msgs []api.Message) map[string]observedNotice {
	out := make(map[string]observedNotice)
	for _, m := range msgs {
		if !messageview.IsHistoryCoverageNotice(m) {
			continue
		}
		from, through, _ := coverageNoticeInterval(m)
		digest, _ := fittedMessageDigest(m)
		sid := modelcall.MessageSourceID(modelcall.PromptSourceTierHistory, 0, m)
		out[sid] = observedNotice{sourceID: sid, from: from, through: through, digest: digest}
	}
	return out
}

func hasOmissionNoticeReceipt(receipts []modelcall.PromptChangeReceipt, sourceID string) bool {
	for _, rc := range receipts {
		if rc.Kind == modelcall.ReceiptOmissionInterval && rc.Tier == modelcall.PromptSourceTierHistory && rc.SourceID == sourceID {
			return true
		}
	}
	return false
}

func intervalCoveredBy(omissions []modelcall.HistoryOmissionInterval, from, through int64) bool {
	for _, iv := range omissions {
		if iv.From <= from && iv.Through >= through {
			return true
		}
	}
	return false
}

// assertCoverageNoticeReceiptLaw verifies the invariant over any adjacent pair
// of dispatched requests in one boot:
//   - every coverage notice that newly appears, moves/changes, or disappears
//     carries its own scoped ReceiptOmissionInterval;
//   - when coverage notices are unchanged and no cutoff advanced, no
//     ReceiptOmissionInterval is emitted;
//   - HistoryCut.Omissions and Provenance.Omissions truthfully include every
//     parseable coverage notice interval present in cur.
func assertCoverageNoticeReceiptLaw(t *testing.T, label string, prev, cur modelcall.CompletionRequest) {
	t.Helper()
	prevNotices := extractObservedNotices(prev.Messages)
	curNotices := extractObservedNotices(cur.Messages)
	facts, receipts := cur.Provenance.History.Transition(prev.Provenance.History, prev.Provenance.History.Present)

	anyNoticeDelta := false
	for sid, curN := range curNotices {
		if curN.from > 0 && curN.through >= curN.from {
			if !intervalCoveredBy(cur.Debug.HistoryCut.Omissions, curN.from, curN.through) {
				t.Fatalf("%s: HistoryCut.Omissions %+v does not cover notice %s [%d..%d]",
					label, cur.Debug.HistoryCut.Omissions, sid, curN.from, curN.through)
			}
			if !intervalCoveredBy(cur.Provenance.Omissions, curN.from, curN.through) {
				t.Fatalf("%s: Provenance.Omissions %+v does not cover notice %s [%d..%d]",
					label, cur.Provenance.Omissions, sid, curN.from, curN.through)
			}
		}
		if prevN, existed := prevNotices[sid]; !existed || prevN != curN {
			anyNoticeDelta = true
			if !hasOmissionNoticeReceipt(receipts, sid) {
				t.Fatalf("%s: coverage notice %s appeared/changed with no ReceiptOmissionInterval (change=%q, receipts=%+v)",
					label, sid, facts.Change, receipts)
			}
		}
	}
	for sid := range prevNotices {
		if _, stillPresent := curNotices[sid]; !stillPresent {
			anyNoticeDelta = true
			if !hasOmissionNoticeReceipt(receipts, sid) {
				t.Fatalf("%s: coverage notice %s disappeared with no ReceiptOmissionInterval (change=%q, receipts=%+v)",
					label, sid, facts.Change, receipts)
			}
		}
	}
	if !anyNoticeDelta && facts.Change == "" {
		for _, rc := range receipts {
			if rc.Kind == modelcall.ReceiptOmissionInterval {
				t.Fatalf("%s: plain append emitted unexpected ReceiptOmissionInterval: %+v", label, rc)
			}
		}
	}
}

func newServiceOnStore(t *testing.T, data *store.Repositories, cfg compaction.CompactionConfig) *Service {
	t.Helper()
	workspace := sessionscope.New(data.Sessions)
	m := New(data.Sessions, data.Transcript, data.Compaction, lifecycle.New(data.Sessions), workspace, limits.New(settings.DefaultSessionLimits(), workspace), nil, func(context.Context, *api.Session) bool { return false })
	m.SetDataDir(t.TempDir())
	disableBackgroundCompaction(m, cfg)
	t.Cleanup(func() { waitForBaseline(t, m.Runner) })
	return m
}

func disableBackgroundCompaction(svc *Service, cfg compaction.CompactionConfig) {
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, nil))
	svc.Compactor = nil
}

func TestCoverageNoticeReceiptLawTailAdvanceAndRestart(t *testing.T) {
	ctx := t.Context()
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TriggerPct: 80, HardCeilingPct: 90, TargetPct: 70})
	boot1, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(boot1, cfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Boot 1: seed below UncompactedLimit (256), send one request before restart.
	seed := make([]api.Message, 0, UncompactedLimit-1)
	seed = append(seed, api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Initial task."})
	for i := 1; i < UncompactedLimit-1; i++ {
		role := api.MessageRoleAssistant
		if i%2 == 0 {
			role = api.MessageRoleUser
		}
		seed = append(seed, api.Message{ID: fmt.Sprintf("b1-%03d", i), Role: role, Content: fmt.Sprintf("turn row %d", i)})
	}
	appendAndReload(t, st, sess.ID, seed...)
	reqBoot1 := fitNextSendWithStandingPrompt(t, ctx, boot1, sess, 1)
	if len(extractObservedNotices(reqBoot1.Messages)) != 0 {
		t.Fatal("boot 1 below TailRows must have no coverage notice")
	}

	// Simulate mid-session host restart: fresh Service on the same durable store.
	boot2 := newServiceOnStore(t, st, cfg)
	scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	ledger := providerwire.NewPromptCacheLedger()

	// Boot 2 send 1: still below TailRows=256 (cold baseline for boot 2).
	req1 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 2)
	if len(extractObservedNotices(req1.Messages)) != 0 {
		t.Fatal("boot 2 send 1 below TailRows must have no coverage notice")
	}
	obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 4000, CacheCreationInputTokens: 4000}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "boot 2 send 1 baseline", providerwire.ValidateBreakLedger(obs1))

	// Boot 2 send 2: cross UncompactedLimit=256; Load() advances tail cutoff and inserts
	// host-history-coverage while 131k budget requires FitRequest to drop no extra rows.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "cross-1", Role: api.MessageRoleAssistant, Content: "crossing 1"},
		api.Message{ID: "cross-2", Role: api.MessageRoleUser, Content: "crossing 2"},
	)
	req2 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 3)
	if facts2, _ := req2.Provenance.History.Transition(req1.Provenance.History, req1.Provenance.History.Present); facts2.Change != cutoffTailAdvanced {
		t.Fatalf("boot 2 send 2: expected change=%q, got %q", cutoffTailAdvanced, facts2.Change)
	}
	if len(extractObservedNotices(req2.Messages)) == 0 {
		t.Fatal("boot 2 send 2: expected host-history-coverage notice")
	}
	for _, m := range req2.Messages {
		if messageview.IsHistoryCoverageNotice(m) && (m.RequestAssembly.OmittedFromOrd <= 0 || m.RequestAssembly.OmittedThroughOrd < m.RequestAssembly.OmittedFromOrd) {
			t.Fatalf("boot 2 send 2: coverage notice missing structured RequestAssembly omission interval: %+v", m.RequestAssembly)
		}
	}
	assertCoverageNoticeReceiptLaw(t, "boot 2 send 2 (tail advance)", req1, req2)
	obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3600, CacheReadInputTokens: 200, CacheCreationInputTokens: 3400}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	testutil.FailErr(t, "boot 2 send 2 break ledger", providerwire.ValidateBreakLedger(obs2))

	// Boot 2 send 3: plain append within held tail reserve must emit no omission receipt.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "append-1", Role: api.MessageRoleAssistant, Content: "plain append 1"},
		api.Message{ID: "append-2", Role: api.MessageRoleUser, Content: "plain append 2"},
	)
	req3 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 4)
	assertCoverageNoticeReceiptLaw(t, "boot 2 send 3 (plain append)", req2, req3)
	obs3 := ledger.Observe(scope, req3, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3650, CacheReadInputTokens: 3600, CacheCreationInputTokens: 50}, t0.Add(20*time.Second), t0.Add(21*time.Second), false)
	testutil.FailErr(t, "boot 2 send 3 break ledger", providerwire.ValidateBreakLedger(obs3))

	// Boot 2 send 4: second tail cutoff advance moves the coverage notice interval.
	extra := make([]api.Message, 0, PrefixGridRowStep+12)
	for i := range PrefixGridRowStep + 12 {
		role := api.MessageRoleAssistant
		if i%2 == 1 {
			role = api.MessageRoleUser
		}
		extra = append(extra, api.Message{ID: fmt.Sprintf("adv-%03d", i), Role: role, Content: fmt.Sprintf("advance row %d", i)})
	}
	appendAndReload(t, st, sess.ID, extra...)
	req4 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 5)
	if facts4, _ := req4.Provenance.History.Transition(req3.Provenance.History, req3.Provenance.History.Present); facts4.Change != cutoffTailAdvanced {
		t.Fatalf("boot 2 send 4: expected second tail advance, got change=%q", facts4.Change)
	}
	assertCoverageNoticeReceiptLaw(t, "boot 2 send 4 (second tail advance)", req3, req4)
	obs4 := ledger.Observe(scope, req4, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3600, CacheReadInputTokens: 200, CacheCreationInputTokens: 3400}, t0.Add(30*time.Second), t0.Add(31*time.Second), false)
	testutil.FailErr(t, "boot 2 send 4 break ledger", providerwire.ValidateBreakLedger(obs4))

	// Boot 2 send 5: view adoption covers the omitted range so the notice disappears.
	allRows, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get all rows", err)
	coverRow := allRows[len(allRows)-20]
	testutil.FailErr(t, "put compaction view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: coverRow.Ord,
		CoveredThroughID:  coverRow.ID,
		SourceSeq:         allRows[len(allRows)-1].Seq,
		Messages: []api.Message{{
			ID:           "summary-gen-1",
			Role:         api.MessageRoleSystem,
			Content:      "Summary of earlier history.",
			ContentParts: []api.MessageContentPart{{Source: api.ContentSourceCompactionSummary, Content: "Summary of earlier history."}},
		}},
	}))
	req5 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 6)
	if len(extractObservedNotices(req5.Messages)) != 0 {
		t.Fatalf("boot 2 send 5: expected view adoption to clear coverage notice, got %+v", extractObservedNotices(req5.Messages))
	}
	assertCoverageNoticeReceiptLaw(t, "boot 2 send 5 (view adoption removes notice)", req4, req5)
	if _, receipts5 := req5.Provenance.History.Transition(req4.Provenance.History, req4.Provenance.History.Present); !hasOmissionNoticeReceipt(receipts5, req4.Provenance.History.Notices[0].SourceID) {
		t.Fatalf("boot 2 send 5: expected ReceiptOmissionInterval for the removed notice, got %+v", receipts5)
	}
	// Plain append after view adoption emits no omission receipt and passes break ledger.
	postViewLedger := providerwire.NewPromptCacheLedger()
	obs5 := postViewLedger.Observe(scope, req5, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1200, CacheCreationInputTokens: 1200}, t0.Add(40*time.Second), t0.Add(41*time.Second), false)
	testutil.FailErr(t, "boot 2 send 5 post-view baseline", providerwire.ValidateBreakLedger(obs5))
	appendAndReload(t, st, sess.ID, api.Message{ID: "after-view-1", Role: api.MessageRoleUser, Content: "post-view follow-up"})
	req6 := fitNextSendWithStandingPrompt(t, ctx, boot2, sess, 7)
	assertCoverageNoticeReceiptLaw(t, "boot 2 send 6 (plain append after view adoption)", req5, req6)
	obs6 := postViewLedger.Observe(scope, req6, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1220, CacheReadInputTokens: 1200, CacheCreationInputTokens: 20}, t0.Add(50*time.Second), t0.Add(51*time.Second), false)
	testutil.FailErr(t, "boot 2 send 6 break ledger", providerwire.ValidateBreakLedger(obs6))
}

func TestCoverageNoticeReceiptLawFitOmission(t *testing.T) {
	ctx := t.Context()
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 16384, TriggerPct: 40, HardCeilingPct: 45, TargetPct: 30})
	svc, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(svc, cfg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	ledger := providerwire.NewPromptCacheLedger()

	// Send 1: small history fits without omission.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "u0", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Start."},
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, Content: "Step 1."},
	)
	req1 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 1)
	obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 400}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "fit send 1 baseline", providerwire.ValidateBreakLedger(obs1))

	// Send 2: large messages force FitRequest to omit rows (fit_advanced).
	bigBody := strings.Repeat("payload-segment ", 220)
	batch := make([]api.Message, 0, 30)
	for i := range 30 {
		role := api.MessageRoleAssistant
		if i%2 == 1 {
			role = api.MessageRoleUser
		}
		batch = append(batch, api.Message{ID: fmt.Sprintf("big-%02d", i), Role: role, Content: fmt.Sprintf("block %d %s", i, bigBody)})
	}
	appendAndReload(t, st, sess.ID, batch...)
	req2 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 2)
	if len(extractObservedNotices(req2.Messages)) == 0 {
		t.Fatal("fit send 2: expected coverage notice under tight window")
	}
	assertCoverageNoticeReceiptLaw(t, "fit send 2 (fit/tail omission)", req1, req2)
	obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 4000, CacheReadInputTokens: 200, CacheCreationInputTokens: 3800}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	testutil.FailErr(t, "fit send 2 break ledger", providerwire.ValidateBreakLedger(obs2))

	// Send 3: tiny plain append stays inside reserve and emits no omission receipt.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "tiny-1", Role: api.MessageRoleAssistant, Content: "ok"},
	)
	req3 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 3)
	assertCoverageNoticeReceiptLaw(t, "fit send 3 (plain append)", req2, req3)
	obs3 := ledger.Observe(scope, req3, policy, modelcall.TokenUsage{Present: true, PromptTokens: 4020, CacheReadInputTokens: 4000, CacheCreationInputTokens: 20}, t0.Add(20*time.Second), t0.Add(21*time.Second), false)
	testutil.FailErr(t, "fit send 3 break ledger", providerwire.ValidateBreakLedger(obs3))
}

func TestCoverageNoticeReceiptLawPostViewTailAdvance(t *testing.T) {
	ctx := t.Context()
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TriggerPct: 80, HardCeilingPct: 90, TargetPct: 70})
	svc, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(svc, cfg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed an initial covered prefix + published view, then grow the post-view tail past UncompactedLimit.
	covered := appendAndReload(t, st, sess.ID,
		api.Message{ID: "v-opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Initial view task."},
		api.Message{ID: "v-a1", Role: api.MessageRoleAssistant, Content: "Covered step 1."},
		api.Message{ID: "v-u2", Role: api.MessageRoleUser, Content: "Covered step 2."},
	)
	testutil.FailErr(t, "put initial view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: covered[2].Ord,
		CoveredThroughID:  covered[2].ID,
		SourceSeq:         covered[2].Seq,
		Messages: []api.Message{{
			ID:           "view-sum-1",
			Role:         api.MessageRoleSystem,
			Content:      "Initial summary.",
			ContentParts: []api.MessageContentPart{{Source: api.ContentSourceCompactionSummary, Content: "Initial summary."}},
		}},
	}))

	postView := make([]api.Message, 0, UncompactedLimit-2)
	for i := range UncompactedLimit - 2 {
		role := api.MessageRoleAssistant
		if i%2 == 1 {
			role = api.MessageRoleUser
		}
		postView = append(postView, api.Message{ID: fmt.Sprintf("pv-%03d", i), Role: role, Content: fmt.Sprintf("post-view %d", i)})
	}
	appendAndReload(t, st, sess.ID, postView...)

	scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	ledger := providerwire.NewPromptCacheLedger()

	req1 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 1)
	obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3500, CacheCreationInputTokens: 3500}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "view send 1 baseline", providerwire.ValidateBreakLedger(obs1))

	// Cross UncompactedLimit in post-view tail: projectViewTail inserts host-history-coverage.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "pv-cross-1", Role: api.MessageRoleAssistant, Content: "view tail cross 1"},
		api.Message{ID: "pv-cross-2", Role: api.MessageRoleUser, Content: "view tail cross 2"},
		api.Message{ID: "pv-cross-3", Role: api.MessageRoleAssistant, Content: "view tail cross 3"},
	)
	req2 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 2)
	if len(extractObservedNotices(req2.Messages)) == 0 {
		t.Fatal("view send 2: expected coverage notice when post-view tail crosses UncompactedLimit")
	}
	assertCoverageNoticeReceiptLaw(t, "view send 2 (post-view tail advance)", req1, req2)
	obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3200, CacheReadInputTokens: 300, CacheCreationInputTokens: 2900}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	testutil.FailErr(t, "view send 2 break ledger", providerwire.ValidateBreakLedger(obs2))

	// Plain append after post-view tail advance emits no omission receipt.
	appendAndReload(t, st, sess.ID,
		api.Message{ID: "pv-plain-1", Role: api.MessageRoleUser, Content: "plain post-view append"},
	)
	req3 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 3)
	assertCoverageNoticeReceiptLaw(t, "view send 3 (plain post-view append)", req2, req3)
	obs3 := ledger.Observe(scope, req3, policy, modelcall.TokenUsage{Present: true, PromptTokens: 3220, CacheReadInputTokens: 3200, CacheCreationInputTokens: 20}, t0.Add(20*time.Second), t0.Add(21*time.Second), false)
	testutil.FailErr(t, "view send 3 break ledger", providerwire.ValidateBreakLedger(obs3))
}
