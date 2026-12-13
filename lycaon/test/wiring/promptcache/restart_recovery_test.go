package promptcache

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestPC08ZeroWriteExactReuseAcrossRestartAndExpiry verifies exact zero-write
// cache reuse when canonical reconstruction across a fresh Service restart
// yields the identical wire prefix, plus expiry and KV eviction behavior.
func TestPC08ZeroWriteExactReuseAcrossRestartAndExpiry(t *testing.T) {
	ctx := t.Context()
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
	if out2.simRes.Bins.TotalWrites() != 0 || out2.simRes.Bins.Read != out1.simRes.Bins.TotalWrites() {
		t.Fatalf("identical reconstruction across restart expected zero-write exact reuse (read=%d, writes=0), got %+v",
			out1.simRes.Bins.TotalWrites(), out2.simRes.Bins)
	}
	if out2.obs.StandingChanged || out2.obs.UnattributedEdits != 0 {
		t.Fatalf("exact reuse restart reported unexpected change: %+v", out2.obs)
	}

	// Next feasible append on svc2 converges to append-only reuse with no rebuild.
	pc08AppendToolExchange(t, st, sess.ID, 7, "post-restart pure append observation")
	env.clk.Advance(15 * time.Second)
	out3 := env.dispatch(ctx, eng2, svc2, sess, budgets)
	testutil.FailErr(t, "validate post-restart append", providerwire.ValidateBreakLedger(out3.obs))
	if out3.fitted.Debug.HistoryCut.Change != "" {
		t.Fatalf("post-restart append emitted unexpected cutoff change %q", out3.fitted.Debug.HistoryCut.Change)
	}
	if out3.simRes.Bins.Read < out1.simRes.Bins.TotalWrites() {
		t.Fatalf("post-restart append expected warm prefix read >= %d, got %+v", out1.simRes.Bins.TotalWrites(), out3.simRes.Bins)
	}

	// After 5m history TTL expiry (advance 6m, still inside 1h standing TTL):
	// history rewrites while standing remains warm; no history hit is required.
	env.clk.Advance(6 * time.Minute)
	outExpired := env.dispatch(ctx, eng2, svc2, sess, budgets)
	if outExpired.simRes.Bins.TotalWrites() == 0 {
		t.Fatalf("after 5m history TTL expiry expected history rewrite, got %+v", outExpired.simRes.Bins)
	}
	if outExpired.simRes.Bins.Read == 0 {
		t.Fatalf("after 6m expected 1h standing prefix to remain warm, got %+v", outExpired.simRes.Bins)
	}

	// After runtime KV eviction: no hit is required (full rewrite).
	env.clk.Advance(10 * time.Second)
	env.sim.Evict(env.ns)
	outEvicted := env.dispatch(ctx, eng2, svc2, sess, budgets)
	if outEvicted.simRes.Bins.Read != 0 || outEvicted.simRes.Bins.TotalWrites() == 0 {
		t.Fatalf("after runtime KV eviction expected read=0 and writes>0, got %+v", outEvicted.simRes.Bins)
	}
}

// TestPC08TrackerLossEvictionFitLimitsAndConvergence exercises actual tracker
// loss (fresh Service restart) and actual LRU tracker eviction under active
// fit/body watermarks, concurrent mutation during restart, and a continuous
// no-loss control.
func TestPC08TrackerLossEvictionFitLimitsAndConvergence(t *testing.T) {
	ctx := t.Context()

	t.Run("fit and body watermarks survive restart and LRU eviction with single rebuild then convergence", func(t *testing.T) {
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
		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 25, "compact follow-up observation 25")
		outWarm := env.dispatch(ctx, eng1, svc1, sess, budgets)
		testutil.FailErr(t, "validate svc1 warm append", providerwire.ValidateBreakLedger(outWarm.obs))
		if outWarm.simRes.Bins.Read == 0 {
			t.Fatalf("expected warm cache reads on svc1 before restart, got %+v", outWarm.simRes.Bins)
		}

		// 1. Cold restart: fresh Service over the same SQLite store while simulator
		// cache stays warm remotely.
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
		if outRestart.simRes.Bins.Read == 0 || outRestart.simRes.Bins.TotalWrites() == 0 {
			t.Fatalf("restart with append expected warm standing read>0 and real writes>0, got %+v", outRestart.simRes.Bins)
		}

		// Next feasible append on svc2 MUST converge (no repeated state_rebuilt,
		// warm cache reuse of the rebuilt prefix).
		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 27, "converged append observation 27")
		outConv := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outConv.fitted.Messages)
		testutil.FailErr(t, "validate post-restart convergence", providerwire.ValidateBreakLedger(outConv.obs))
		if outConv.fitted.Debug.HistoryCut.Change == "state_rebuilt" || pc08HasReceiptKind(outConv.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
			t.Fatalf("post-restart append must converge without repeated state_rebuilt: cut=%+v receipts=%+v",
				outConv.fitted.Debug.HistoryCut, outConv.fitted.Provenance.Receipts)
		}
		if outConv.simRes.Bins.Read <= outRestart.simRes.Bins.Read {
			t.Fatalf("post-restart append expected increased cache read over rebuilt prefix (prev read=%d, got %+v)",
				outRestart.simRes.Bins.Read, outConv.simRes.Bins)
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

		// Next feasible append after LRU eviction must again converge without rebuild.
		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 29, "post-eviction converged observation 29")
		outEvictConv := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outEvictConv.fitted.Messages)
		testutil.FailErr(t, "validate post-eviction convergence", providerwire.ValidateBreakLedger(outEvictConv.obs))
		if outEvictConv.fitted.Debug.HistoryCut.Change == "state_rebuilt" || pc08HasReceiptKind(outEvictConv.fitted.Provenance.Receipts, modelcall.ReceiptStateRebuilt) {
			t.Fatalf("post-eviction append emitted repeated state_rebuilt: %+v", outEvictConv.fitted.Debug.HistoryCut)
		}
		if outEvictConv.simRes.Bins.Read == 0 {
			t.Fatalf("post-eviction append expected warm cache read, got %+v", outEvictConv.simRes.Bins)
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

		env.clk.Advance(15 * time.Second)
		pc08AppendToolExchange(t, st, sess.ID, 13, "post-settle append 13")
		outAfter := env.dispatch(ctx, eng2, svc2, sess, budgets)
		pc08AssertLineageValid(t, outAfter.fitted.Messages)
		testutil.FailErr(t, "validate post-settle append", providerwire.ValidateBreakLedger(outAfter.obs))
		if outAfter.fitted.Debug.HistoryCut.Change != "" {
			t.Fatalf("post-settle append expected empty cutoff change, got %q", outAfter.fitted.Debug.HistoryCut.Change)
		}
		if outAfter.simRes.Bins.Read < outSettled.simRes.Bins.Read {
			t.Fatalf("post-settle append expected warm prefix reuse (settled read=%d, got %+v)", outSettled.simRes.Bins.Read, outAfter.simRes.Bins)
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
		warmTokens := prev.simRes.Bins.TotalWrites()
		if warmTokens == 0 {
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
			if cur.simRes.Bins.Read < warmTokens {
				t.Fatalf("control step %d lost warm prefix: read=%d < prior warm=%d", step, cur.simRes.Bins.Read, warmTokens)
			}
			warmTokens = cur.simRes.Bins.Read + cur.simRes.Bins.TotalWrites()
		}
		if rebuildsAfterCold != 0 {
			t.Fatalf("continuous no-loss control emitted %d rebuilds, want 0", rebuildsAfterCold)
		}
	})
}
