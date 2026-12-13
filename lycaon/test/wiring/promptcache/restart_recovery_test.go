package promptcache

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestPC08ZeroWriteExactReuseAcrossRestartAndExpiry verifies exact zero-write
// cache reuse when canonical reconstruction across a fresh Service restart
// yields the identical wire prefix, with separate subtests for TTL expiry and
// runtime KV eviction.
func TestPC08ZeroWriteExactReuseAcrossRestartAndExpiry(t *testing.T) {
	ctx := t.Context()

	t.Run("exact zero-write reuse across fresh Service restart and append-only convergence", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Run a bounded session to verify zero-write exact reuse after restart.",
		})
		testutil.FailErr(t, "seed opener", err)
		for i := 1; i <= 6; i++ {
			pc08AppendToolExchange(t, st, sess.ID, i, fmt.Sprintf("canonical tool observation %02d", i))
		}

		cfg := compaction.DefaultCompactionConfig()
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)

		// Service 1: initial cold send warms standing (1h) and history (5m).
		eng1 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc1 := pc08NewHistoryService(t, st, cfg)
		out1 := env.dispatch(ctx, eng1, svc1, sess, budgets)
		testutil.FailErr(t, "validate cold send", providerwire.ValidateBreakLedger(out1.obs))
		if out1.simRes.Bins.TotalWrites() == 0 || out1.simRes.Bins.Read != 0 {
			t.Fatalf("cold send expected writes>0 and read=0, got %+v", out1.simRes.Bins)
		}
		priorCheckpoint := pc08EligibleCheckpointTokens(out1.simRes)

		// Cold restart: fresh Service + fresh AssemblyEngine over the SAME SQLite
		// store while remote simulator cache stays warm (within 5m history TTL).
		env.clk.Advance(30 * time.Second)
		eng2 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc2 := pc08NewHistoryService(t, st, cfg)
		out2 := env.dispatch(ctx, eng2, svc2, sess, budgets)
		testutil.FailErr(t, "validate restart exact reuse", providerwire.ValidateBreakLedger(out2.obs))
		if !bytes.Equal(out1.wire, out2.wire) {
			t.Fatalf("canonical reconstruction across restart differed (len %d vs %d)", len(out1.wire), len(out2.wire))
		}
		_, _, wTok2 := pc08AssertRewrittenIntervals(t, "zero-write restart", out2.simRes, priorCheckpoint, 0)
		if wTok2 != 0 || out2.simRes.Bins.Read != priorCheckpoint {
			t.Fatalf("identical reconstruction across restart expected zero-write exact reuse (read=%d, writes=0), got %+v",
				priorCheckpoint, out2.simRes.Bins)
		}
		if out2.obs.StandingChanged || out2.obs.UnattributedEdits != 0 {
			t.Fatalf("exact reuse restart reported unexpected change: %+v", out2.obs)
		}

		// Next feasible append on svc2 reuses 100% of priorCheckpoint and writes
		// ONLY the incremental appended delta at 5m TTL.
		pc08AppendToolExchange(t, st, sess.ID, 7, "post-restart pure append observation")
		env.clk.Advance(15 * time.Second)
		out3 := env.dispatch(ctx, eng2, svc2, sess, budgets)
		testutil.FailErr(t, "validate post-restart append", providerwire.ValidateBreakLedger(out3.obs))
		if out3.fitted.Debug.HistoryCut.Change != "" {
			t.Fatalf("post-restart append emitted unexpected cutoff change %q", out3.fitted.Debug.HistoryCut.Change)
		}
		wStart3, _, wTok3 := pc08AssertRewrittenIntervals(t, "post-restart append", out3.simRes, priorCheckpoint, 5*time.Minute)
		if out3.simRes.Bins.Read != priorCheckpoint || wStart3 != priorCheckpoint || wTok3 != pc08EligibleCheckpointTokens(out3.simRes)-priorCheckpoint {
			t.Fatalf("post-restart append expected exact reuse=%d and incremental write from %d, got read=%d writeStart=%d writeTok=%d",
				priorCheckpoint, priorCheckpoint, out3.simRes.Bins.Read, wStart3, wTok3)
		}
	})

	t.Run("history TTL expiry rewrites history while 1h standing stays warm", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Verify 5m history TTL expiry leaves 1h standing warm.",
		})
		testutil.FailErr(t, "seed opener", err)
		for i := 1; i <= 4; i++ {
			pc08AppendToolExchange(t, st, sess.ID, i, fmt.Sprintf("expiry observation %02d", i))
		}

		cfg := compaction.DefaultCompactionConfig()
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}
		t0 := time.Date(2026, 12, 13, 9, 30, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)
		eng := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc := pc08NewHistoryService(t, st, cfg)

		out1 := env.dispatch(ctx, eng, svc, sess, budgets)
		testutil.FailErr(t, "validate cold send", providerwire.ValidateBreakLedger(out1.obs))
		standingTok := pc08StandingCheckpointTokens(out1.parsed)
		if standingTok == 0 {
			t.Fatal("expected non-zero 1h standing checkpoint tokens")
		}

		// Advance 6m (past 5m history TTL, within 1h standing TTL).
		env.clk.Advance(6 * time.Minute)
		outExpired := env.dispatch(ctx, eng, svc, sess, budgets)
		wStart, _, wTok := pc08AssertRewrittenIntervals(t, "history TTL expiry", outExpired.simRes, standingTok, 5*time.Minute)
		if outExpired.simRes.Bins.Read != standingTok || wStart != standingTok || wTok == 0 {
			t.Fatalf("after 5m history TTL expiry expected standing read=%d and history rewrite from %d, got read=%d writeStart=%d writeTok=%d",
				standingTok, standingTok, outExpired.simRes.Bins.Read, wStart, wTok)
		}
	})

	t.Run("runtime KV eviction requires no hit and rewrites full eligible prefix", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Verify runtime KV eviction requires no hit.",
		})
		testutil.FailErr(t, "seed opener", err)
		for i := 1; i <= 4; i++ {
			pc08AppendToolExchange(t, st, sess.ID, i, fmt.Sprintf("kv eviction observation %02d", i))
		}

		cfg := compaction.DefaultCompactionConfig()
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}
		t0 := time.Date(2026, 12, 13, 9, 45, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)
		eng := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc := pc08NewHistoryService(t, st, cfg)

		out1 := env.dispatch(ctx, eng, svc, sess, budgets)
		testutil.FailErr(t, "validate cold send", providerwire.ValidateBreakLedger(out1.obs))

		env.clk.Advance(10 * time.Second)
		env.sim.Evict(env.ns)
		outEvicted := env.dispatch(ctx, eng, svc, sess, budgets)
		if outEvicted.simRes.Bins.Read != 0 || outEvicted.simRes.Bins.TotalWrites() == 0 {
			t.Fatalf("after runtime KV eviction expected read=0 and writes>0, got %+v", outEvicted.simRes.Bins)
		}
	})
}

// TestPC08TrackerLossEvictionFitLimitsAndConvergence exercises actual tracker
// loss (fresh Service restart) and actual LRU tracker eviction under active
// fit/body watermarks, concurrent mutation during restart, and a continuous
// no-loss control.
func TestPC08TrackerLossEvictionFitLimitsAndConvergence(t *testing.T) {
	ctx := t.Context()

	t.Run("fit and body watermarks survive restart and LRU eviction with single rebuild then append-only convergence", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Work through large tool outputs under fit and body limits.",
		})
		testutil.FailErr(t, "seed opener", err)

		// Tight ceiling so FitRequest genuinely triggers both tool-body projection
		// and fit cutoff advancement, populating held watermarks in svc1.
		cfg := compaction.DefaultCompactionConfig()
		cfg.ModelContextWindow = 65536
		cfg.HardCeilingTokens = 20000
		cfg.TargetTokens = 10000
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}

		largeBody := strings.Repeat("detailed tool output payload for fit and body watermark verification. ", 420)
		for i := 1; i <= 24; i++ {
			pc08AppendToolExchange(t, st, sess.ID, i, largeBody)
		}

		t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)
		eng1 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
		svc1 := pc08NewHistoryService(t, st, cfg)

		// Drive initial warm-up + append on svc1 so svc1 holds non-zero fit/body
		// watermarks and remote simulator cache is warm.
		out1 := env.dispatch(ctx, eng1, svc1, sess, budgets)
		testutil.FailErr(t, "validate svc1 initial fit", providerwire.ValidateBreakLedger(out1.obs))
		if out1.fitted.Debug.HistoryCut.FitOrd == 0 && out1.fitted.Debug.HistoryCut.BodiesOrd == 0 {
			t.Fatalf("expected active fit or body watermark under tight ceiling, got %+v", out1.fitted.Debug.HistoryCut)
		}
		standingTok := pc08StandingCheckpointTokens(out1.parsed)
		if standingTok == 0 {
			t.Fatal("expected non-zero 1h standing checkpoint tokens")
		}
		warm1Checkpoint := pc08EligibleCheckpointTokens(out1.simRes)

		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 25, "compact follow-up observation 25")
		outWarm := env.dispatch(ctx, eng1, svc1, sess, budgets)
		testutil.FailErr(t, "validate svc1 warm append", providerwire.ValidateBreakLedger(outWarm.obs))
		pc08AssertRewrittenIntervals(t, "svc1 warm append", outWarm.simRes, warm1Checkpoint, 5*time.Minute)

		// 1. Cold restart: fresh Service over the same SQLite store while simulator
		// cache stays warm remotely. Measure the exact rewritten interval and per-TTL
		// charges (0 at 1h standing, actual history delta at 5m).
		env.clk.Advance(20 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 26, "post-restart observation 26")
		eng2 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
		svc2 := pc08NewHistoryService(t, st, cfg)
		outRestart := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outRestart.fitted.Messages)
		testutil.FailErr(t, "validate fresh-service restart", providerwire.ValidateBreakLedger(outRestart.obs))
		if outRestart.obs.StandingChanged {
			t.Fatalf("standing must remain identical across restart: %+v", outRestart.obs)
		}
		if outRestart.fitted.Debug.HistoryCut.Change != "state_rebuilt" {
			t.Fatalf("fresh Service after tracker loss expected cutoff change state_rebuilt, got %q", outRestart.fitted.Debug.HistoryCut.Change)
		}
		if !pc08HasReceiptKind(outRestart.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
			t.Fatalf("fresh Service after tracker loss expected production ReceiptStateRebuilt, got %+v", outRestart.fitted.Provenance.Receipts)
		}
		restartWriteStart, restartWriteEnd, restartWriteTok := pc08AssertRewrittenIntervals(t, "fresh-service restart", outRestart.simRes, standingTok, 5*time.Minute)
		if restartWriteTok == 0 || restartWriteStart < standingTok {
			t.Fatalf("restart expected non-zero 5m write after standing (%d), got start=%d end=%d tok=%d",
				standingTok, restartWriteStart, restartWriteEnd, restartWriteTok)
		}
		rebuiltCheckpoint := pc08EligibleCheckpointTokens(outRestart.simRes)

		// Next feasible append on svc2 MUST converge: exact reuse through
		// rebuiltCheckpoint (zero partial rewrites of rebuilt prefix) and strictly
		// append-only incremental write at 5m TTL.
		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 27, "converged append observation 27")
		outConv := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outConv.fitted.Messages)
		testutil.FailErr(t, "validate post-restart convergence", providerwire.ValidateBreakLedger(outConv.obs))
		if outConv.fitted.Debug.HistoryCut.Change == "state_rebuilt" || pc08HasReceiptKind(outConv.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
			t.Fatalf("post-restart append must converge without repeated state_rebuilt: cut=%+v receipts=%+v",
				outConv.fitted.Debug.HistoryCut, outConv.fitted.Provenance.Receipts)
		}
		convWriteStart, _, convWriteTok := pc08AssertRewrittenIntervals(t, "post-restart convergence", outConv.simRes, rebuiltCheckpoint, 5*time.Minute)
		if outConv.simRes.Bins.Read != rebuiltCheckpoint || convWriteStart != rebuiltCheckpoint || convWriteTok != pc08EligibleCheckpointTokens(outConv.simRes)-rebuiltCheckpoint {
			t.Fatalf("post-restart append must reuse exact rebuiltCheckpoint=%d with strictly incremental write, got read=%d writeStart=%d writeTok=%d eligible=%d",
				rebuiltCheckpoint, outConv.simRes.Bins.Read, convWriteStart, convWriteTok, pc08EligibleCheckpointTokens(outConv.simRes))
		}

		// 2. Real LRU tracker eviction on svc2: touch > scopedstore.DefaultEntries
		// distinct sessions through svc2.Load so svc2's bounded cutoff LRU genuinely
		// evicts sess.ID.
		for i := 0; i < scopedstore.DefaultEntries+8; i++ {
			dummy, derr := st.Sessions.Create(ctx, api.CreateSessionRequest{
				Posture: api.SessionPostureBuild,
			}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create eviction session", derr)
			dummy.AgentType = orchestration.ProfileCoordinator
			merr := st.Transcript.AppendMessages(ctx, dummy.ID, api.Message{
				ID:      fmt.Sprintf("evict-msg-%d", i),
				Role:    api.MessageRoleUser,
				Content: "evict",
			})
			testutil.FailErr(t, "seed eviction session", merr)
			_, lerr := svc2.Load(ctx, dummy)
			testutil.FailErr(t, "load eviction session", lerr)
		}

		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 28, "post-eviction observation 28")
		outEvict := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outEvict.fitted.Messages)
		testutil.FailErr(t, "validate post-eviction rebuild", providerwire.ValidateBreakLedger(outEvict.obs))
		if outEvict.fitted.Debug.HistoryCut.Change != "state_rebuilt" {
			t.Fatalf("LRU tracker eviction expected state_rebuilt, got %q", outEvict.fitted.Debug.HistoryCut.Change)
		}
		_, _, evictWriteTok := pc08AssertRewrittenIntervals(t, "post-eviction rebuild", outEvict.simRes, standingTok, 5*time.Minute)
		if evictWriteTok == 0 {
			t.Fatalf("post-eviction rebuild expected 5m history write>0, got %+v", outEvict.simRes.Bins)
		}
		evictCheckpoint := pc08EligibleCheckpointTokens(outEvict.simRes)

		// Next feasible append after LRU eviction must again reuse exact
		// evictCheckpoint and write only the incremental appended delta.
		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 29, "post-eviction converged observation 29")
		outEvictConv := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outEvictConv.fitted.Messages)
		testutil.FailErr(t, "validate post-eviction convergence", providerwire.ValidateBreakLedger(outEvictConv.obs))
		if outEvictConv.fitted.Debug.HistoryCut.Change == "state_rebuilt" || pc08HasReceiptKind(outEvictConv.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
			t.Fatalf("post-eviction append emitted repeated state_rebuilt: %+v", outEvictConv.fitted.Debug.HistoryCut)
		}
		ecWriteStart, _, ecWriteTok := pc08AssertRewrittenIntervals(t, "post-eviction convergence", outEvictConv.simRes, evictCheckpoint, 5*time.Minute)
		if outEvictConv.simRes.Bins.Read != evictCheckpoint || ecWriteStart != evictCheckpoint || ecWriteTok != pc08EligibleCheckpointTokens(outEvictConv.simRes)-evictCheckpoint {
			t.Fatalf("post-eviction append must reuse exact evictCheckpoint=%d with strictly incremental write, got read=%d writeStart=%d writeTok=%d eligible=%d",
				evictCheckpoint, outEvictConv.simRes.Bins.Read, ecWriteStart, ecWriteTok, pc08EligibleCheckpointTokens(outEvictConv.simRes))
		}
	})

	t.Run("concurrent mutation during restart stays lineage-valid and converges", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Verify concurrent mutation during restart.",
		})
		testutil.FailErr(t, "seed opener", err)
		for i := 1; i <= 8; i++ {
			pc08AppendToolExchange(t, st, sess.ID, i, fmt.Sprintf("baseline exchange %02d", i))
		}

		cfg := compaction.DefaultCompactionConfig()
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}
		t0 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)

		eng1 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc1 := pc08NewHistoryService(t, st, cfg)
		out1 := env.dispatch(ctx, eng1, svc1, sess, budgets)
		testutil.FailErr(t, "validate pre-restart baseline", providerwire.ValidateBreakLedger(out1.obs))

		// Construct fresh Service concurrently with durable transcript appends.
		env.clk.Advance(20 * time.Second)
		eng2 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc2 := pc08NewHistoryService(t, st, cfg)

		startCh := make(chan struct{})
		var (
			wg        sync.WaitGroup
			mutateErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			for i := 9; i <= 12; i++ {
				if err := pc08AppendToolExchangeErr(ctx, st, sess.ID, i, fmt.Sprintf("concurrent restart exchange %02d", i)); err != nil {
					mutateErr = err
					return
				}
			}
		}()
		close(startCh)
		outDuring := env.dispatch(ctx, eng2, svc2, sess, budgets)
		wg.Wait()
		testutil.FailErr(t, "concurrent transcript mutation", mutateErr)

		pc08AssertLineageValid(t, outDuring.fitted.Messages)
		testutil.FailErr(t, "validate dispatch during concurrent mutation", providerwire.ValidateBreakLedger(outDuring.obs))
		if outDuring.obs.StandingChanged {
			t.Fatalf("standing changed during concurrent restart mutation: %+v", outDuring.obs)
		}

		// After concurrent mutations settle, next dispatch + subsequent append converge.
		env.clk.Advance(15 * time.Second)
		outSettled := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outSettled.fitted.Messages)
		testutil.FailErr(t, "validate settled post-concurrent dispatch", providerwire.ValidateBreakLedger(outSettled.obs))
		if outSettled.fitted.Debug.HistoryCut.Change == "state_rebuilt" {
			t.Fatalf("settled dispatch after restart emitted repeated state_rebuilt: %+v", outSettled.fitted.Debug.HistoryCut)
		}
		settledCheckpoint := pc08EligibleCheckpointTokens(outSettled.simRes)

		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 13, "post-settle append 13")
		outAfter := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outAfter.fitted.Messages)
		testutil.FailErr(t, "validate post-settle append", providerwire.ValidateBreakLedger(outAfter.obs))
		if outAfter.fitted.Debug.HistoryCut.Change != "" {
			t.Fatalf("post-settle append expected empty cutoff change, got %q", outAfter.fitted.Debug.HistoryCut.Change)
		}
		wStart, _, wTok := pc08AssertRewrittenIntervals(t, "post-settle append", outAfter.simRes, settledCheckpoint, 5*time.Minute)
		if outAfter.simRes.Bins.Read != settledCheckpoint || wStart != settledCheckpoint || wTok != pc08EligibleCheckpointTokens(outAfter.simRes)-settledCheckpoint {
			t.Fatalf("post-settle append expected exact reuse=%d and strictly incremental write, got read=%d writeStart=%d writeTok=%d",
				settledCheckpoint, outAfter.simRes.Bins.Read, wStart, wTok)
		}
	})

	t.Run("continuous no-loss control emits zero rebuilds and preserves warm prefix", func(t *testing.T) {
		workspaceDir := t.TempDir()
		st := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
			Posture: api.SessionPostureBuild,
		}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		sess.AgentType = orchestration.ProfileCoordinator
		sess.WorkspacePath = workspaceDir

		err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID:      "opener",
			Role:    api.MessageRoleUser,
			Content: "Continuous no-loss append-only control run.",
		})
		testutil.FailErr(t, "seed opener", err)
		pc08AppendToolExchange(t, st, sess.ID, 1, "initial exchange 01")

		cfg := compaction.DefaultCompactionConfig()
		budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}
		t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		env := newPC08DispatchEnv(t, t0, sess.ID)
		eng := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep"})
		svc := pc08NewHistoryService(t, st, cfg)

		prev := env.dispatch(ctx, eng, svc, sess, budgets)
		testutil.FailErr(t, "validate control step 0", providerwire.ValidateBreakLedger(prev.obs))
		priorCheckpoint := pc08EligibleCheckpointTokens(prev.simRes)
		if priorCheckpoint == 0 {
			t.Fatalf("control step 0 expected cold writes>0, got %+v", prev.simRes.Bins)
		}

		rebuildsAfterCold := 0
		for step := 2; step <= 8; step++ {
			env.clk.Advance(15 * time.Second)
			pc08AppendToolExchange(t, st, sess.ID, step, fmt.Sprintf("continuous append exchange %02d", step))
			cur := env.dispatch(ctx, eng, svc, sess, budgets)
			testutil.FailErr(t, fmt.Sprintf("validate control step %d", step), providerwire.ValidateBreakLedger(cur.obs))
			if cur.fitted.Debug.HistoryCut.Change == "state_rebuilt" || pc08HasReceiptKind(cur.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
				rebuildsAfterCold++
			}
			if cur.fitted.Debug.HistoryCut.Change != "" {
				t.Fatalf("control step %d emitted unexpected cutoff change %q", step, cur.fitted.Debug.HistoryCut.Change)
			}
			if cur.obs.StandingChanged || cur.obs.UnattributedEdits != 0 {
				t.Fatalf("control step %d reported standing change or unattributed edit: %+v", step, cur.obs)
			}
			wStart, _, wTok := pc08AssertRewrittenIntervals(t, fmt.Sprintf("control step %d", step), cur.simRes, priorCheckpoint, 5*time.Minute)
			if cur.simRes.Bins.Read != priorCheckpoint || wStart != priorCheckpoint || wTok != pc08EligibleCheckpointTokens(cur.simRes)-priorCheckpoint {
				t.Fatalf("control step %d expected exact reuse=%d and incremental write from %d, got read=%d writeStart=%d writeTok=%d",
					step, priorCheckpoint, priorCheckpoint, cur.simRes.Bins.Read, wStart, wTok)
			}
			priorCheckpoint = pc08EligibleCheckpointTokens(cur.simRes)
		}
		if rebuildsAfterCold != 0 {
			t.Fatalf("continuous no-loss control emitted %d rebuilds, want 0", rebuildsAfterCold)
		}
	})

	t.Run("snapshot and fallback parity preserves surviving old intent and omission range across restart", func(t *testing.T) {
		assertOpeningAndOmission := func(t *testing.T, label string, msgs []api.Message) string {
			t.Helper()
			openerIdx, noticeIdx, firstTailIdx := -1, -1, -1
			var firstTailOrd int64
			for i, m := range msgs {
				if m.ID == "opener" {
					openerIdx = i
				}
				if messageview.IsHistoryCoverageNotice(m) {
					noticeIdx = i
				}
				if firstTailIdx < 0 && m.Ord > 1 {
					firstTailIdx = i
					firstTailOrd = m.Ord
				}
			}
			if openerIdx < 0 {
				t.Fatalf("%s: surviving old intent opener missing from fitted messages", label)
			}
			if noticeIdx < 0 {
				t.Fatalf("%s: expected host-history-coverage omission notice under tight fit", label)
			}
			if !(openerIdx < noticeIdx && noticeIdx < firstTailIdx) {
				t.Fatalf("%s: expected opener(%d) < notice(%d) < firstTail(%d, ord=%d)",
					label, openerIdx, noticeIdx, firstTailIdx, firstTailOrd)
			}
			sig := msgs[noticeIdx].HostSignalID
			rest, ok := strings.CutPrefix(sig, "history-omission:")
			if !ok {
				t.Fatalf("%s: omission notice missing history-omission signal: %q", label, sig)
			}
			fromStr, throughStr, ok := strings.Cut(rest, ":")
			if !ok {
				t.Fatalf("%s: malformed omission signal %q", label, sig)
			}
			fromOrd, err1 := strconv.ParseInt(fromStr, 10, 64)
			throughOrd, err2 := strconv.ParseInt(throughStr, 10, 64)
			if err1 != nil || err2 != nil || fromOrd != 2 || throughOrd != firstTailOrd-1 {
				t.Fatalf("%s: omission signal %q = (%d..%d), want exact 2..%d (excluding retained ord 1)",
					label, sig, fromOrd, throughOrd, firstTailOrd-1)
			}
			for _, m := range msgs {
				if m.Ord >= fromOrd && m.Ord <= throughOrd {
					t.Fatalf("%s: omission signal %q overlaps retained row ord=%d (%s)",
						label, sig, m.Ord, m.ID)
				}
			}
			return msgs[openerIdx].Content
		}

		runMode := func(t *testing.T, useSnapshot bool) (wireInit, wireWarm, wireRestart, wireConv []byte) {
			t.Helper()
			workspaceDir := t.TempDir()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
				Posture: api.SessionPostureBuild,
			}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			sess.AgentType = orchestration.ProfileCoordinator
			sess.WorkspacePath = workspaceDir

			err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
				ID:      "opener",
				Role:    api.MessageRoleUser,
				Content: "Surviving old user intent that must remain stable ahead of omission notices.",
			})
			testutil.FailErr(t, "seed opener", err)

			cfg := compaction.DefaultCompactionConfig()
			cfg.ModelContextWindow = 65536
			cfg.HardCeilingTokens = 20000
			cfg.TargetTokens = 10000
			budgets := pc08FixedBudgets{window: cfg.ModelContextWindow}

			largeBody := strings.Repeat("snapshot-fallback parity payload under omission bounds. ", 420)
			for i := 1; i <= 24; i++ {
				pc08AppendToolExchange(t, st, sess.ID, i, largeBody)
			}

			t0 := time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC)
			env := newPC08DispatchEnv(t, t0, sess.ID)
			eng1 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
			svc1 := pc08NewHistoryServiceWithMode(t, st, cfg, useSnapshot)

			out1 := env.dispatch(ctx, eng1, svc1, sess, budgets)
			testutil.FailErr(t, "validate initial", providerwire.ValidateBreakLedger(out1.obs))
			openerContent := assertOpeningAndOmission(t, "initial", out1.fitted.Messages)
			standingTok := pc08StandingCheckpointTokens(out1.parsed)

			env.clk.Advance(15 * time.Second)
			pc08AppendToolExchange(t, st, sess.ID, 25, "warm append observation 25")
			outWarm := env.dispatch(ctx, eng1, svc1, sess, budgets)
			testutil.FailErr(t, "validate warm", providerwire.ValidateBreakLedger(outWarm.obs))
			if got := assertOpeningAndOmission(t, "warm", outWarm.fitted.Messages); got != openerContent {
				t.Fatalf("opening evidence changed on warm append: %q vs %q", openerContent, got)
			}

			// Fresh Service restart preserving remote simulator cache.
			env.clk.Advance(20 * time.Second)
			pc08AppendToolExchange(t, st, sess.ID, 26, "post-restart observation 26")
			eng2 := pc08AssemblyEngine(t, workspaceDir, false, []string{"read", "grep", "edit"})
			svc2 := pc08NewHistoryServiceWithMode(t, st, cfg, useSnapshot)
			outRestart := env.dispatch(ctx, eng2, svc2, sess, budgets)
			pc08AssertLineageValid(t, outRestart.fitted.Messages)
			testutil.FailErr(t, "validate restart", providerwire.ValidateBreakLedger(outRestart.obs))
			if got := assertOpeningAndOmission(t, "restart", outRestart.fitted.Messages); got != openerContent {
				t.Fatalf("opening evidence changed on restart: %q vs %q", openerContent, got)
			}
			pc08AssertRewrittenIntervals(t, "restart", outRestart.simRes, standingTok, 5*time.Minute)
			rebuiltCheckpoint := pc08EligibleCheckpointTokens(outRestart.simRes)

			env.clk.Advance(15 * time.Second)
			pc08AppendToolExchange(t, st, sess.ID, 27, "converged observation 27")
			outConv := env.dispatch(ctx, eng2, svc2, sess, budgets)
			pc08AssertLineageValid(t, outConv.fitted.Messages)
			testutil.FailErr(t, "validate converged", providerwire.ValidateBreakLedger(outConv.obs))
			if got := assertOpeningAndOmission(t, "converged", outConv.fitted.Messages); got != openerContent {
				t.Fatalf("opening evidence changed on convergence: %q vs %q", openerContent, got)
			}
			wStart, _, wTok := pc08AssertRewrittenIntervals(t, "converged", outConv.simRes, rebuiltCheckpoint, 5*time.Minute)
			if outConv.simRes.Bins.Read != rebuiltCheckpoint || wStart != rebuiltCheckpoint || wTok != pc08EligibleCheckpointTokens(outConv.simRes)-rebuiltCheckpoint {
				t.Fatalf("converged append expected exact reuse=%d and incremental write from %d, got read=%d writeStart=%d writeTok=%d",
					rebuiltCheckpoint, rebuiltCheckpoint, outConv.simRes.Bins.Read, wStart, wTok)
			}
			return out1.wire, outWarm.wire, outRestart.wire, outConv.wire
		}

		snapInit, snapWarm, snapRestart, snapConv := runMode(t, true)
		fbInit, fbWarm, fbRestart, fbConv := runMode(t, false)
		if !bytes.Equal(snapInit, fbInit) {
			t.Fatalf("snapshot vs fallback initial wire differed (len %d vs %d)", len(snapInit), len(fbInit))
		}
		if !bytes.Equal(snapWarm, fbWarm) {
			t.Fatalf("snapshot vs fallback warm wire differed (len %d vs %d)", len(snapWarm), len(fbWarm))
		}
		if !bytes.Equal(snapRestart, fbRestart) {
			t.Fatalf("snapshot vs fallback restart wire differed (len %d vs %d)", len(snapRestart), len(fbRestart))
		}
		if !bytes.Equal(snapConv, fbConv) {
			t.Fatalf("snapshot vs fallback converged wire differed (len %d vs %d)", len(snapConv), len(fbConv))
		}
	})

	t.Run("later distinct surviving intent preserves exact disjoint omission ranges across snapshot fallback and restart", func(t *testing.T) {
		assertDisjointIntentProjection := func(t *testing.T, label string, rows []api.Message) (sig string, intentContent string) {
			t.Helper()
			var noticeIndices []int
			intentIdx := -1
			firstTailIdx := -1
			var firstTailOrd int64
			for i, m := range rows {
				if messageview.IsHistoryCoverageNotice(m) {
					noticeIndices = append(noticeIndices, i)
				}
				if m.ID == "later-intent" {
					intentIdx = i
				}
				if firstTailIdx < 0 && m.Ord > 6 {
					firstTailIdx = i
					firstTailOrd = m.Ord
				}
			}
			if intentIdx < 0 || rows[intentIdx].Ord != 6 {
				t.Fatalf("%s: later surviving intent (ord 6) missing from projected rows", label)
			}
			if len(noticeIndices) != 2 {
				t.Fatalf("%s: expected 2 disjoint omission notices around ord 6, got %d (%v)", label, len(noticeIndices), noticeIndices)
			}
			n1, n2 := noticeIndices[0], noticeIndices[1]
			if !(n1 < intentIdx && intentIdx < n2 && n2 < firstTailIdx) {
				t.Fatalf("%s: expected notice1(%d) < later-intent(%d) < notice2(%d) < firstTail(%d, ord=%d)",
					label, n1, intentIdx, n2, firstTailIdx, firstTailOrd)
			}
			wantSig1 := "history-omission:1:5"
			wantSig2 := fmt.Sprintf("history-omission:7:%d", firstTailOrd-1)
			if rows[n1].HostSignalID != wantSig1 {
				t.Fatalf("%s: first disjoint notice signal = %q, want %q", label, rows[n1].HostSignalID, wantSig1)
			}
			if rows[n2].HostSignalID != wantSig2 {
				t.Fatalf("%s: second disjoint notice signal = %q, want %q", label, rows[n2].HostSignalID, wantSig2)
			}
			for _, m := range rows {
				if (m.Ord >= 1 && m.Ord <= 5) || (m.Ord >= 7 && m.Ord <= firstTailOrd-1) {
					t.Fatalf("%s: disjoint omission notices overlap retained row ord=%d (%s)", label, m.Ord, m.ID)
				}
			}
			// Verify PromptProvenance classifies both disjoint notices as
			// omission_notice with distinct SourceIDs.
			provMsgs := make([]api.Message, 0, len(rows)+1)
			provMsgs = append(provMsgs, api.Message{
				Role:                  api.MessageRoleSystem,
				Content:               "standing",
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
			provMsgs = append(provMsgs, rows...)
			provMsgs[len(provMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
			prov := modelcall.BuildPromptProvenance(provMsgs, nil, "disjoint-intent", orchestration.ProfileCoordinator, "wf:1")
			omissionIDs := map[string]bool{}
			for _, src := range prov.Sources {
				if src.RowKind == "omission_notice" {
					if src.Tier != modelcall.PromptSourceTierHistory {
						t.Fatalf("%s: omission notice %q classified in tier %q, want history", label, src.SourceID, src.Tier)
					}
					if omissionIDs[src.SourceID] {
						t.Fatalf("%s: duplicate omission_notice SourceID %q in PromptProvenance", label, src.SourceID)
					}
					omissionIDs[src.SourceID] = true
				}
			}
			if len(omissionIDs) != 2 {
				t.Fatalf("%s: PromptProvenance expected 2 distinct omission_notice SourceIDs, got %d (%v)", label, len(omissionIDs), omissionIDs)
			}
			var b strings.Builder
			for _, m := range rows {
				fmt.Fprintf(&b, "%s:%d:%s|", m.ID, m.Ord, m.HostSignalID)
			}
			return b.String(), rows[intentIdx].Content
		}

		runMode := func(t *testing.T, useSnapshot bool) (sigInit, sigWarm, sigRestart, sigConv string) {
			t.Helper()
			workspaceDir := t.TempDir()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
				Posture: api.SessionPostureBuild,
			}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			sess.AgentType = orchestration.ProfileCoordinator
			sess.WorkspacePath = workspaceDir

			// Turn 1: earlier opener (ord 1) + 2 small exchanges (ord 2..5).
			err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
				ID:      "earlier-opener",
				Role:    api.MessageRoleUser,
				Content: "Earlier turn opener that is omitted once later turn fills the tail.",
			})
			testutil.FailErr(t, "seed earlier opener", err)
			pc08AppendToolExchange(t, st, sess.ID, 1, "earlier turn observation 1")
			pc08AppendToolExchange(t, st, sess.ID, 2, "earlier turn observation 2")

			// Turn 2: later distinct surviving intent (ord 6) + 24 large exchanges (ord 7..54).
			err = st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
				ID:      "later-intent",
				Role:    api.MessageRoleUser,
				Content: "Later distinct surviving user intent at ord 6.",
			})
			testutil.FailErr(t, "seed later intent", err)
			// Refresh session snapshot so CurrentTurn reflects Turn 2.
			sess, err = st.Sessions.Get(ctx, sess.ID)
			testutil.FailErr(t, "reload session", err)
			sess.AgentType = orchestration.ProfileCoordinator
			sess.WorkspacePath = workspaceDir

			cfg := compaction.DefaultCompactionConfig()
			cfg.ModelContextWindow = 65536
			cfg.HardCeilingTokens = 20000
			cfg.TargetTokens = 10000

			largeBody := strings.Repeat("later-intent disjoint omission parity payload. ", 420)
			for i := 3; i <= 26; i++ {
				pc08AppendToolExchange(t, st, sess.ID, i, largeBody)
			}

			svc1 := pc08NewHistoryServiceWithMode(t, st, cfg, useSnapshot)
			rows1, err := svc1.Load(ctx, sess)
			testutil.FailErr(t, "load initial", err)
			var intentContent string
			sigInit, intentContent = assertDisjointIntentProjection(t, "initial", rows1)

			pc08AppendToolExchange(t, st, sess.ID, 27, "warm append observation 27")
			rowsWarm, err := svc1.Load(ctx, sess)
			testutil.FailErr(t, "load warm", err)
			var gotContent string
			sigWarm, gotContent = assertDisjointIntentProjection(t, "warm", rowsWarm)
			if gotContent != intentContent {
				t.Fatalf("later surviving intent changed on warm append: %q vs %q", intentContent, gotContent)
			}

			// Fresh Service restart over the same durable SQLite store.
			pc08AppendToolExchange(t, st, sess.ID, 28, "post-restart observation 28")
			svc2 := pc08NewHistoryServiceWithMode(t, st, cfg, useSnapshot)
			rowsRestart, err := svc2.Load(ctx, sess)
			testutil.FailErr(t, "load restart", err)
			sigRestart, gotContent = assertDisjointIntentProjection(t, "restart", rowsRestart)
			if gotContent != intentContent {
				t.Fatalf("later surviving intent changed on restart: %q vs %q", intentContent, gotContent)
			}

			pc08AppendToolExchange(t, st, sess.ID, 29, "post-restart converged observation 29")
			rowsConv, err := svc2.Load(ctx, sess)
			testutil.FailErr(t, "load converged", err)
			sigConv, gotContent = assertDisjointIntentProjection(t, "converged", rowsConv)
			if gotContent != intentContent {
				t.Fatalf("later surviving intent changed on convergence: %q vs %q", intentContent, gotContent)
			}
			return sigInit, sigWarm, sigRestart, sigConv
		}

		sInit, sWarm, sRestart, sConv := runMode(t, true)
		fInit, fWarm, fRestart, fConv := runMode(t, false)
		if sInit != fInit || sWarm != fWarm || sRestart != fRestart || sConv != fConv {
			t.Fatalf("snapshot vs fallback disjoint-intent projections differed:\ninit: %q vs %q\nwarm: %q vs %q\nrestart: %q vs %q\nconv: %q vs %q",
				sInit, fInit, sWarm, fWarm, sRestart, fRestart, sConv, fConv)
		}
	})
}
