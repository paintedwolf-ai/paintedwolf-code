package decide_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
)

func enabled(k, chunk int, weight float64) decide.Policies {
	return decide.Policies{decide.SiteProjectSearch: decide.RerankPolicy{
		Enabled: true, Deadline: time.Second, MaxCandidates: k, Chunk: chunk, Weight: weight,
	}}
}

// chunkFake answers Rank per chunk from a scripted table keyed by candidate text.
type chunkFake struct {
	decidetest.Fake
	byText map[string]float64
}

func (f *chunkFake) Rank(ctx context.Context, head decide.Head, task string, candidates []string) ([]float64, decide.Engine, error) {
	if _, _, err := f.Fake.Rank(ctx, head, task, candidates); err != nil {
		return nil, decide.Engine{}, err
	}
	out := make([]float64, len(candidates))
	for i, c := range candidates {
		out[i] = f.byText[c]
	}
	return out, decide.Engine{Name: "fake", Model: "scripted"}, nil
}

func TestRerankBlendsTheLexicalTopKInChunks(t *testing.T) {
	t.Parallel()
	fake := &chunkFake{byText: map[string]float64{"a": 4, "b": 0, "c": 2, "d": 4}}
	rr := decide.Reranker{Decider: fake, Policies: enabled(3, 2, 1)}
	lexical := []float64{0.1, 0.9, 0.5, 0.0}
	got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "find it", lexical, []string{"a", "b", "c", "d"})
	if outcome.Abstained || outcome.Scored != 3 || outcome.Candidates != 4 {
		t.Fatalf("outcome = %+v", outcome)
	}
	// Top three by lexical are b, c, a; d never reaches the engine.
	want := []float64{0.1 + 1, 0.9 + 0, 0.5 + 0.5, 0.0}
	if !slices.Equal(got, want) {
		t.Fatalf("blended = %v want %v", got, want)
	}
	if len(fake.Ranks) != 2 || len(fake.Ranks[0].Candidates) != 2 || len(fake.Ranks[1].Candidates) != 1 {
		t.Fatalf("chunks = %+v", fake.Ranks)
	}
	if !slices.Equal(fake.Ranks[0].Candidates, []string{"b", "c"}) {
		t.Fatalf("first chunk must carry the lexical leaders: %v", fake.Ranks[0].Candidates)
	}
	if &got[0] == &lexical[0] {
		t.Fatal("result must not alias the input")
	}
}

func TestRerankAbstainsWithoutChangingOrder(t *testing.T) {
	t.Parallel()
	lexical := []float64{0.3, 0.2}
	texts := []string{"x", "y"}
	cases := []struct {
		name string
		rr   decide.Reranker
		task string
		want decide.AbstainReason
	}{
		{"disabled", decide.Reranker{Decider: &decidetest.Fake{}, Policies: nil}, "t", decide.AbstainSiteDisabled},
		{"no engine", decide.Reranker{Policies: enabled(2, 2, 1)}, "t", decide.AbstainEngineUnavailable},
		{"unavailable", decide.Reranker{Decider: &decidetest.Fake{Unavailable: true}, Policies: enabled(2, 2, 1)}, "t", decide.AbstainEngineUnavailable},
		{"no task", decide.Reranker{Decider: &decidetest.Fake{}, Policies: enabled(2, 2, 1)}, "  ", decide.AbstainNoTask},
		{"fault", decide.Reranker{Decider: &decidetest.Fake{Err: errors.New("boom")}, Policies: enabled(2, 2, 1)}, "t", decide.AbstainEngineFault},
	}
	for _, tc := range cases {
		got, outcome := tc.rr.Rerank(context.Background(), decide.SiteProjectSearch, tc.task, lexical, texts)
		if !outcome.Abstained || outcome.Reason != tc.want || (tc.want == decide.AbstainEngineFault) != (outcome.Fault != "") {
			t.Fatalf("%s: outcome = %+v", tc.name, outcome)
		}
		if !slices.Equal(got, lexical) {
			t.Fatalf("%s: abstention changed scores: %v", tc.name, got)
		}
	}
	single, outcome := (decide.Reranker{Decider: &decidetest.Fake{}, Policies: enabled(2, 2, 1)}).Rerank(context.Background(), decide.SiteProjectSearch, "t", []float64{1}, []string{"only"})
	if !outcome.Abstained || outcome.Reason != decide.AbstainNothingToRank || len(single) != 1 {
		t.Fatalf("single candidate outcome = %+v", outcome)
	}
}

// stallFake never answers, standing in for a warming engine.
type stallFake struct{ decidetest.Fake }

func (*stallFake) Rank(ctx context.Context, _ decide.Head, _ string, _ []string) ([]float64, decide.Engine, error) {
	<-ctx.Done()
	return nil, decide.Engine{}, ctx.Err()
}

func TestRerankSkipsASiteTheEngineCannotServeInTime(t *testing.T) {
	t.Parallel()
	texts := make([]string, 32)
	lexical := make([]float64, 32)
	for i := range texts {
		texts[i] = string(rune('a' + i))
		lexical[i] = float64(32 - i)
	}
	// Two chunks of 16 at 600 ms each cannot finish within the 1 s deadline.
	slow := &decidetest.Fake{ReferenceTime: 600 * time.Millisecond}
	rr := decide.Reranker{Decider: slow, Policies: enabled(32, 16, 1)}
	out, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "t", lexical, texts)
	if !outcome.Abstained || outcome.Reason != decide.AbstainTooSlow || !slices.Equal(out, lexical) {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(slow.Ranks) != 0 {
		t.Fatalf("a site the engine cannot serve in time still asked it: %d calls", len(slow.Ranks))
	}
	// One chunk fits, and so does an engine that has not measured itself.
	if _, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "t", lexical[:16], texts[:16]); outcome.Abstained {
		t.Fatalf("one chunk within the deadline abstained: %+v", outcome)
	}
	unmeasured := decide.Reranker{Decider: &decidetest.Fake{}, Policies: enabled(32, 16, 1)}
	if _, outcome := unmeasured.Rerank(context.Background(), decide.SiteProjectSearch, "t", lexical, texts); outcome.Abstained {
		t.Fatalf("an unmeasured engine abstained: %+v", outcome)
	}
}

func TestRerankHonoursTheDeadline(t *testing.T) {
	t.Parallel()
	policies := decide.Policies{decide.SiteProjectSearch: decide.RerankPolicy{Enabled: true, Deadline: 30 * time.Millisecond, MaxCandidates: 4, Chunk: 4, Weight: 1}}
	rr := decide.Reranker{Decider: &stallFake{}, Policies: policies}
	lexical := []float64{0.5, 0.4}
	got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "t", lexical, []string{"a", "b"})
	if !outcome.Abstained || outcome.Reason != decide.AbstainDeadline || !slices.Equal(got, lexical) {
		t.Fatalf("outcome = %+v scores = %v", outcome, got)
	}
}

func TestRerankObservesEveryCall(t *testing.T) {
	t.Parallel()
	var seen []decide.Observation
	rr := decide.Reranker{Decider: &decidetest.Fake{Scores: []float64{4, 2}}, Policies: enabled(2, 2, 2), Observe: func(o decide.Observation) { seen = append(seen, o) }}
	rr.Rerank(context.Background(), decide.SiteProjectSearch, "t", []float64{0, 0}, []string{"p", "q"})
	rr.Rerank(context.Background(), decide.SiteProjectSearch, "", []float64{0, 0}, []string{"p", "q"})
	if len(seen) != 2 {
		t.Fatalf("observations = %d", len(seen))
	}
	if seen[0].Unit[0] != 1 || seen[0].Unit[1] != 0.5 || seen[0].Blended[0] != 2 || seen[0].Blended[1] != 1 {
		t.Fatalf("scored observation = %+v", seen[0])
	}
	if !seen[1].Outcome.Abstained || seen[1].Unit != nil {
		t.Fatalf("abstained observation = %+v", seen[1])
	}
	if !rr.Active(decide.SiteProjectSearch) || rr.Active(decide.SiteWebPages) {
		t.Fatal("Active must follow the site policy")
	}
}

func TestObserverAloneKeepsASiteActiveAndAbstains(t *testing.T) {
	t.Parallel()
	var seen []decide.Observation
	rr := decide.Reranker{Policies: enabled(2, 2, 1), Observe: func(o decide.Observation) { seen = append(seen, o) }}
	if !rr.Active(decide.SiteProjectSearch) {
		t.Fatal("an observer must see what the site offers even without an engine")
	}
	got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "t", []float64{0.2, 0.1}, []string{"a", "b"})
	if !outcome.Abstained || outcome.Reason != decide.AbstainEngineUnavailable || !slices.Equal(got, []float64{0.2, 0.1}) {
		t.Fatalf("outcome = %+v scores = %v", outcome, got)
	}
	if len(seen) != 1 || len(seen[0].Texts) != 2 {
		t.Fatalf("observation = %+v", seen)
	}
	if (decide.Reranker{Policies: enabled(2, 2, 1)}).Active(decide.SiteProjectSearch) {
		t.Fatal("without an engine or an observer a site must stay inactive")
	}
}

// failOnSecondChunkFake succeeds on the first Rank call and fails on the second.
type failOnSecondChunkFake struct {
	decidetest.Fake
	byText map[string]float64
	calls  int
}

func (f *failOnSecondChunkFake) Rank(ctx context.Context, head decide.Head, task string, candidates []string) ([]float64, decide.Engine, error) {
	f.calls++
	if f.calls == 2 {
		return nil, decide.Engine{}, errors.New("second chunk failed")
	}
	if _, _, err := f.Fake.Rank(ctx, head, task, candidates); err != nil {
		return nil, decide.Engine{}, err
	}
	out := make([]float64, len(candidates))
	for i, c := range candidates {
		out[i] = f.byText[c]
	}
	return out, decide.Engine{Name: "fake", Model: "chunk-fail"}, nil
}

// nonCoopFake ignores context cancellation and stays blocked until release is closed.
type nonCoopFake struct {
	decidetest.Fake
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (f *nonCoopFake) Rank(_ context.Context, _ decide.Head, _ string, candidates []string) ([]float64, decide.Engine, error) {
	close(f.entered)
	<-f.release
	defer close(f.done)
	out := make([]float64, len(candidates))
	for i := range out {
		out[i] = 10
	}
	return out, decide.Engine{Name: "fake", Model: "noncoop"}, nil
}

// headScopedFake reports loaded only for the configured head.
type headScopedFake struct {
	decidetest.Fake
	loadedHead decide.Head
}

func (f *headScopedFake) Loaded(head decide.Head) bool {
	return head == f.loadedHead
}

func TestRerankFallbackSliceIndependenceAndSecondChunkRollback(t *testing.T) {
	t.Parallel()
	// Non-monotone lexical input where chunk 1 succeeds with scores that would flip the winner,
	// then chunk 2 fails; outer rerank must discard chunk 1 and return an independent copy of original lexical.
	lexical := []float64{1.0, 5.0, 3.0, 4.0}
	orig := slices.Clone(lexical)
	texts := []string{"c0", "c1", "c2", "c3"}

	var seen []decide.Observation
	ledger := decide.NewRerankLedger()
	failFake := &failOnSecondChunkFake{byText: map[string]float64{"c1": 0, "c3": 100, "c2": 100, "c0": 100}}
	rr := decide.Reranker{
		Decider:  failFake,
		Policies: enabled(4, 2, 2.0),
		Observe:  func(o decide.Observation) { seen = append(seen, o) },
	}
	got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "find winner", lexical, texts)
	if !outcome.Abstained || outcome.Reason != decide.AbstainEngineFault || outcome.Scored != 0 {
		t.Fatalf("second-chunk failure outcome = %+v, want abstained engine_fault with scored=0", outcome)
	}
	if !slices.Equal(got, orig) || !slices.Equal(lexical, orig) {
		t.Fatalf("scores mutated on fault: got=%v lexical=%v orig=%v", got, lexical, orig)
	}
	if len(seen) != 1 || seen[0].Unit != nil || !seen[0].Outcome.Abstained {
		t.Fatalf("expected single abstained observation with nil Unit, got %+v", seen)
	}
	ledger.Record(outcome)
	if ledger.Receipt() != nil {
		t.Fatalf("expected absent ledger receipt on abstention, got %+v", ledger.Receipt())
	}
	// Returned slice must be independent of caller lexical slice.
	got[0] = 999
	if lexical[0] != orig[0] {
		t.Fatalf("mutating returned slice aliased caller lexical: lexical=%v", lexical)
	}
	lexical[1] = -999
	if got[1] != orig[1] {
		t.Fatalf("mutating caller lexical aliased returned slice: got=%v", got)
	}

	// All-good control with same shape produces blended scores and records ledger receipt.
	goodLexical := slices.Clone(orig)
	goodLedger := decide.NewRerankLedger()
	goodFake := &chunkFake{byText: map[string]float64{"c1": 0, "c3": 4, "c2": 2, "c0": 1}}
	goodRR := decide.Reranker{Decider: goodFake, Policies: enabled(4, 2, 2.0)}
	blended, goodOut := goodRR.Rerank(context.Background(), decide.SiteProjectSearch, "find winner", goodLexical, texts)
	if goodOut.Abstained || goodOut.Scored != 4 {
		t.Fatalf("all-good control outcome = %+v", goodOut)
	}
	if blended[3] <= blended[1] {
		t.Fatalf("expected c3 to overtake c1 in all-good control, got %v", blended)
	}
	goodLedger.Record(goodOut)
	if goodLedger.Receipt() == nil {
		t.Fatal("expected ledger receipt for all-good control")
	}
}

func TestRerankFinalPartialBatchMembershipAndTiesStraddlingK(t *testing.T) {
	t.Parallel()
	// 5 candidates, MaxCandidates=3, Chunk=2 => chunk 1 has 2 items, final partial batch has 1 item.
	// Candidates "t1" and "t2" tie at lexical score 4.0 straddling K=3; stable top-K keeps "t1" and excludes "t2".
	lexical := []float64{10, 8, 4, 4, 1}
	texts := []string{"top1", "top2", "tie-in", "tie-out", "tail"}
	fake := &chunkFake{byText: map[string]float64{
		"top1": 1, "top2": 2, "tie-in": 4, "tie-out": 99, "tail": 99,
	}}
	rr := decide.Reranker{Decider: fake, Policies: enabled(3, 2, 2.0)}
	got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "partial-task", lexical, texts)
	if outcome.Abstained || outcome.Scored != 3 {
		t.Fatalf("outcome = %+v, want scored=3", outcome)
	}
	if len(fake.Ranks) != 2 {
		t.Fatalf("expected 2 chunks (2 + 1), got %d", len(fake.Ranks))
	}
	if !slices.Equal(fake.Ranks[0].Candidates, []string{"top1", "top2"}) ||
		!slices.Equal(fake.Ranks[1].Candidates, []string{"tie-in"}) {
		t.Fatalf("unexpected offered candidates: %+v", fake.Ranks)
	}
	for _, call := range fake.Ranks {
		if call.Task != "partial-task" || call.Head != decide.HeadCodeRank {
			t.Fatalf("unexpected call metadata: %+v", call)
		}
	}
	// Excluded tie-out and tail remain strictly unchanged at their lexical scores.
	if got[3] != 4 || got[4] != 1 {
		t.Fatalf("excluded candidates modified: got=%v", got)
	}
	// Final partial-batch member "tie-in" received its boost (4 + 2.0*1.0 = 6.0).
	if got[2] != 6 {
		t.Fatalf("final partial-batch member score = %v, want 6", got[2])
	}
}

func TestRerankBoundedReturnWithNoncooperativeFake(t *testing.T) {
	t.Parallel()
	nc := &nonCoopFake{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(nc.release) }) }
	t.Cleanup(release)

	type rerankResult struct {
		got     []float64
		outcome decide.Outcome
	}
	rerankDone := make(chan rerankResult, 1)
	callerExited := make(chan struct{})

	var obsMu sync.Mutex
	var seen []decide.Observation
	ledger := decide.NewRerankLedger()
	policies := decide.Policies{decide.SiteProjectSearch: decide.RerankPolicy{
		Enabled: true, Deadline: 25 * time.Millisecond, MaxCandidates: 2, Chunk: 2, Weight: 1,
	}}
	rr := decide.Reranker{
		Decider:  nc,
		Policies: policies,
		Observe: func(o decide.Observation) {
			obsMu.Lock()
			seen = append(seen, o)
			obsMu.Unlock()
		},
	}
	lexical := []float64{3.5, 1.5}
	orig := slices.Clone(lexical)

	go func() {
		defer close(callerExited)
		got, outcome := rr.Rerank(context.Background(), decide.SiteProjectSearch, "slow", lexical, []string{"a", "b"})
		rerankDone <- rerankResult{got: got, outcome: outcome}
	}()

	const watchdog = 2 * time.Second
	select {
	case <-nc.entered:
	case <-time.After(watchdog):
		t.Fatal("noncooperative fake Rank was never entered before watchdog expired")
	}

	// Rerank must return on deadline while nc.release is still held open.
	var res rerankResult
	select {
	case res = <-rerankDone:
	case <-time.After(watchdog):
		t.Fatal("Rerank did not return while noncooperative fake was still blocked")
	}
	select {
	case <-callerExited:
	case <-time.After(watchdog):
		t.Fatal("Rerank caller goroutine did not exit after delivering result")
	}
	if !res.outcome.Abstained || res.outcome.Reason != decide.AbstainDeadline || res.outcome.Scored != 0 {
		t.Fatalf("noncooperative fake outcome = %+v, want deadline abstention", res.outcome)
	}
	if !slices.Equal(res.got, orig) {
		t.Fatalf("got=%v, want orig=%v", res.got, orig)
	}

	// Release the held fake and join the fake goroutine; late completion must not emit a second observation or receipt.
	release()
	select {
	case <-nc.done:
	case <-time.After(watchdog):
		t.Fatal("noncooperative fake goroutine did not exit after release")
	}

	obsMu.Lock()
	obsCopy := slices.Clone(seen)
	obsMu.Unlock()
	if len(obsCopy) != 1 || obsCopy[0].Unit != nil {
		t.Fatalf("expected single abstained observation after late release, got %+v", obsCopy)
	}
	ledger.Record(res.outcome)
	if ledger.Receipt() != nil {
		t.Fatalf("expected no ledger receipt after late release, got %+v", ledger.Receipt())
	}
}

func TestRerankExactAbstentionReasonsAndHeadIsolation(t *testing.T) {
	t.Parallel()
	lexical := []float64{2, 1}
	orig := slices.Clone(lexical)

	// Length mismatch.
	rrMismatch := decide.Reranker{Decider: &decidetest.Fake{}, Policies: enabled(2, 2, 1)}
	got, out := rrMismatch.Rerank(context.Background(), decide.SiteProjectSearch, "t", lexical, []string{"only-one"})
	if !out.Abstained || out.Reason != decide.AbstainCandidateMismatch || !slices.Equal(got, orig) {
		t.Fatalf("length mismatch outcome = %+v got=%v", out, got)
	}

	// Pre-canceled context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	got, out = rrMismatch.Rerank(canceledCtx, decide.SiteProjectSearch, "t", lexical, []string{"a", "b"})
	if !out.Abstained || out.Reason != decide.AbstainCanceled || !slices.Equal(got, orig) {
		t.Fatalf("canceled outcome = %+v got=%v", out, got)
	}

	// Code-only loaded fake rejects web site with head-not-loaded, while observer alone keeps site Active.
	webPolicy := decide.Policies{decide.SiteWebPages: decide.RerankPolicy{
		Enabled: true, Deadline: time.Second, MaxCandidates: 2, Chunk: 2, Weight: 1,
	}}
	codeOnly := &headScopedFake{loadedHead: decide.HeadCodeRank}
	rrWebNoObs := decide.Reranker{Decider: codeOnly, Policies: webPolicy}
	if rrWebNoObs.Active(decide.SiteWebPages) {
		t.Fatal("web site must be inactive when only code head is loaded and no observer is attached")
	}
	var obs []decide.Observation
	rrWebWithObs := decide.Reranker{Decider: codeOnly, Policies: webPolicy, Observe: func(o decide.Observation) { obs = append(obs, o) }}
	if !rrWebWithObs.Active(decide.SiteWebPages) {
		t.Fatal("observer must keep enabled web site active even without web head loaded")
	}
	got, out = rrWebWithObs.Rerank(context.Background(), decide.SiteWebPages, "t", lexical, []string{"a", "b"})
	if !out.Abstained || out.Reason != decide.AbstainHeadNotLoaded || !slices.Equal(got, orig) {
		t.Fatalf("unloaded head outcome = %+v got=%v", out, got)
	}
	if len(obs) != 1 || obs[0].Unit != nil {
		t.Fatalf("expected single abstained observation for unloaded head, got %+v", obs)
	}
}

type ignoreCtxFake struct {
	decidetest.Fake
	calls atomic.Int32
}

func (f *ignoreCtxFake) Rank(_ context.Context, _ decide.Head, _ string, candidates []string) ([]float64, decide.Engine, error) {
	f.calls.Add(1)
	out := make([]float64, len(candidates))
	for i := range out {
		out[i] = 4
	}
	return out, decide.Engine{Name: "ignore-ctx"}, nil
}

func TestRerankAlreadyCanceledDoesNotStartEngine(t *testing.T) {
	t.Parallel()

	t.Run("canceled", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			lexical := []float64{2, 1}
			orig := slices.Clone(lexical)

			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()

			fake := &ignoreCtxFake{}
			rr := decide.Reranker{Decider: fake, Policies: enabled(2, 2, 1)}
			got, out := rr.Rerank(canceledCtx, decide.SiteProjectSearch, "t", lexical, []string{"a", "b"})
			synctest.Wait()
			if calls := fake.calls.Load(); calls != 0 {
				t.Fatalf("engine called %d times for already-canceled context, want 0", calls)
			}
			if !out.Abstained || out.Reason != decide.AbstainCanceled {
				t.Fatalf("canceled outcome = %+v, want abstained canceled", out)
			}
			if !slices.Equal(got, orig) {
				t.Fatalf("scores changed on canceled context: got %v want %v", got, orig)
			}
		})
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			lexical := []float64{2, 1}
			orig := slices.Clone(lexical)

			expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancelExpired()

			fake := &ignoreCtxFake{}
			rr := decide.Reranker{Decider: fake, Policies: enabled(2, 2, 1)}
			got, out := rr.Rerank(expiredCtx, decide.SiteProjectSearch, "t", lexical, []string{"a", "b"})
			synctest.Wait()
			if calls := fake.calls.Load(); calls != 0 {
				t.Fatalf("engine called %d times for already-expired context, want 0", calls)
			}
			if !out.Abstained || out.Reason != decide.AbstainDeadline {
				t.Fatalf("expired outcome = %+v, want abstained deadline", out)
			}
			if !slices.Equal(got, orig) {
				t.Fatalf("scores changed on expired context: got %v want %v", got, orig)
			}
		})
	})
}
