package promptcachesim_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

func charUnitCounter() sim.UnitCounter {
	return sim.NewUnitFixtureCounter("fixture:1-tok-per-char", func(s string) []string {
		out := make([]string, 0, len(s))
		for _, r := range s {
			out = append(out, string(r))
		}
		return out
	})
}

func blockResidencyProfile(blockSize int) sim.ResolvedProfile {
	pol := providerprofile.PromptCachePolicy{
		Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix, SessionKey: true,
	}
	return sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "gpt-4.1",
		sim.WithTokenBounds(sim.TokenBounds{MinEligible: blockSize, Known: true}),
		sim.WithResidency(sim.ResidencyScenario{
			Name: "openai-block-4", ColdAfter: 10 * time.Minute, BlockSizeTokens: blockSize,
		}))
}

func marshalOpenAIMsgs(t *testing.T, msgs []map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"model": "gpt-4.1", "messages": msgs})
	testutil.FailErr(t, "marshal openai msgs", err)
	return raw
}

func TestBlockIdentityRoleAndToolCallIDIsolation(t *testing.T) {
	counter := charUnitCounter()
	prof := blockResidencyProfile(4)
	ns := sim.Namespace{RouteID: "openai", Model: "gpt-4.1", WorkspaceScope: "ws-blk-id"}

	t.Run("role change user vs assistant with identical text must miss", func(t *testing.T) {
		eng := sim.NewSimulator(nil)
		pUser, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "user", "content": "abcdefgh"},
			{"role": "user", "content": "stablesuf"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse user", err)
		_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pUser})
		testutil.FailErr(t, "seed user", err)

		pAsst, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "assistant", "content": "abcdefgh"},
			{"role": "user", "content": "stablesuf"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse assistant", err)
		rAsst, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pAsst})
		testutil.FailErr(t, "sim assistant", err)
		if rAsst.Bins.Read != 0 {
			t.Fatalf("role change falsely read %d tokens (want 0)", rAsst.Bins.Read)
		}
	})

	t.Run("tool_call_id change with identical text must miss", func(t *testing.T) {
		eng := sim.NewSimulator(nil)
		p1, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "tool", "tool_call_id": "call_1", "content": "abcdefgh"},
			{"role": "user", "content": "stablesuf"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse tool call_1", err)
		_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p1})
		testutil.FailErr(t, "seed tool call_1", err)

		p2, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "tool", "tool_call_id": "call_2", "content": "abcdefgh"},
			{"role": "user", "content": "stablesuf"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse tool call_2", err)
		r2, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p2})
		testutil.FailErr(t, "sim tool call_2", err)
		if r2.Bins.Read != 0 {
			t.Fatalf("tool_call_id change falsely read %d tokens (want 0)", r2.Bins.Read)
		}
	})
}

func TestBlockExtensionAndOffsetMultiPositionBlocks(t *testing.T) {
	counter := charUnitCounter()
	prof := blockResidencyProfile(4)
	ns := sim.Namespace{RouteID: "openai", Model: "gpt-4.1", WorkspaceScope: "ws-blk-ext"}

	t.Run("4-token position extended to 8 tokens reuses first 4-token block", func(t *testing.T) {
		eng := sim.NewSimulator(nil)
		p4, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "user", "content": "abcd"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse 4-tok", err)
		_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p4})
		testutil.FailErr(t, "seed 4-tok", err)

		p8, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "user", "content": "abcdefgh"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse 8-tok", err)
		r8, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p8})
		testutil.FailErr(t, "sim 8-tok", err)
		if r8.Bins.Read != 4 || r8.Bins.Uncached != 4 {
			t.Fatalf("4->8 extension bins = %+v, want read=4 uncached=4", r8.Bins)
		}
	})

	t.Run("offset block spanning pos0 (2 tok) + pos1 (6 tok) reuses first 4-token block", func(t *testing.T) {
		eng := sim.NewSimulator(nil)
		pSeed, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "system", "content": "ab"},
			{"role": "user", "content": "cdefgh"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse offset seed", err)
		_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pSeed})
		testutil.FailErr(t, "seed offset", err)

		pMut, err := sim.ParseOpenAIRequest(marshalOpenAIMsgs(t, []map[string]any{
			{"role": "system", "content": "ab"},
			{"role": "user", "content": "cdXXXX"},
		}), nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse offset mutated", err)
		rMut, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pMut})
		testutil.FailErr(t, "sim offset mutated", err)
		if rMut.Bins.Read != 4 || rMut.Bins.Uncached != 4 {
			t.Fatalf("offset multi-position block bins = %+v, want read=4 uncached=4", rMut.Bins)
		}
	})

	t.Run("BPE counter declares CanSplitUnits false and stays position-granular", func(t *testing.T) {
		bpe, err := sim.CounterForModel("gpt-4.1")
		testutil.FailErr(t, "bpe counter", err)
		if bpe.CanSplitUnits() {
			t.Fatal("BPE counter must not claim CanSplitUnits() without exact token-ID boundaries")
		}
	})
}
