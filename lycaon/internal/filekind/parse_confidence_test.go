package filekind

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/tsparse"
)

func buildGoSampleWithExactBrokenLines(totalLines, brokenCount int) []byte {
	// 2 header lines + (totalLines - 2) interleaved declarations, no semicolons so only Go is nominated.
	bodyLines := totalLines - 2
	var b strings.Builder
	b.WriteString("package p\nfunc f() {}\n")
	brokenPlaced := 0
	for i := 0; i < bodyLines; i++ {
		if brokenPlaced < brokenCount && i%2 == 0 {
			fmt.Fprintf(&b, "var a%d = =\n", i)
			brokenPlaced++
		} else {
			fmt.Fprintf(&b, "var b%d = %d\n", i, i)
		}
	}
	return []byte(b.String())
}

func countAllOutermostErrors(t *testing.T, lang *gotreesitter.Language, src []byte) int {
	t.Helper()
	tree, err := tsparse.Parse(t.Context(), lang, src, tsparse.Analysis)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	defer tree.Release()
	var count int
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if n.IsError() || n.IsMissing() {
			count++
			return
		}
		for i := 0; i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(tree.RootNode())
	return count
}

func TestParseConfidenceFloorAccuracyAt160And200Lines(t *testing.T) {
	goLang := grammars.DetectLanguageByName("go").Language()

	cases := []struct {
		name         string
		totalLines   int
		brokenCount  int
		wantTier     int
		wantLanguage string
	}{
		{"clean-short", 60, 0, TierParseConfidence, "go"},
		{"clean-long", 200, 0, TierParseConfidence, "go"},
		{"exact-floor-16-of-160", 160, 16, TierParseConfidence, "go"},
		{"below-floor-17-of-160", 160, 17, TierRegexDegraded, ""},
		{"corrupt-40-of-200", 200, 40, TierRegexDegraded, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildGoSampleWithExactBrokenLines(tc.totalLines, tc.brokenCount)
			sample := truncateHeadSample(raw)
			if len(sample) != len(raw) {
				t.Fatalf("sample truncated (%d vs %d); fixture must fit in head sample budget", len(sample), len(raw))
			}
			if lines := nonEmptyLineCount(sample); lines != tc.totalLines {
				t.Fatalf("nonEmptyLineCount = %d, want %d", lines, tc.totalLines)
			}
			cands := nominateParseCandidates(sample)
			if len(cands) != 1 || cands[0] != "go" {
				t.Fatalf("nominateParseCandidates = %v, want [go]", cands)
			}
			if gotErrs := countAllOutermostErrors(t, goLang, sample); gotErrs != tc.brokenCount {
				t.Fatalf("independent outermost error count = %d, want %d", gotErrs, tc.brokenCount)
			}

			res := Detect(t.Context(), DetectReq{
				Filename:   "notes.qqq",
				HeadSample: raw,
				Mode:       DepthDeep,
			})
			if res.Tier != tc.wantTier {
				t.Fatalf("tier = %d, want %d (grammar=%+v)", res.Tier, tc.wantTier, res.Grammar)
			}
			gotLang := ""
			if res.Grammar != nil {
				gotLang = res.Grammar.Name
			}
			if gotLang != tc.wantLanguage {
				t.Fatalf("grammar = %q, want %q", gotLang, tc.wantLanguage)
			}
		})
	}
}

func TestParseConfidenceTieVsUniqueAndCancellation(t *testing.T) {
	// Shared JS/TS syntax with { and ; nominates multiple grammars and declines on tie.
	shared := []byte("function add(a, b) { return a + b; }\nconst total = add(1, 2);\n")
	cands := nominateParseCandidates(shared)
	if len(cands) < 2 {
		t.Fatalf("expected multiple candidates for shared JS/TS sample, got %v", cands)
	}
	tieRes := Detect(t.Context(), DetectReq{Filename: "ambig.qqq", HeadSample: shared, Mode: DepthDeep})
	if tieRes.Tier != TierRegexDegraded || tieRes.Grammar != nil {
		t.Fatalf("ambiguous JS/TS sample should decline on tie, got tier=%d grammar=%+v", tieRes.Tier, tieRes.Grammar)
	}

	// Pre-canceled context declines Tier 3 cleanly.
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	preRes := Detect(preCtx, DetectReq{
		Filename:   "notes.qqq",
		HeadSample: buildGoSampleWithExactBrokenLines(20, 0),
		Mode:       DepthDeep,
	})
	if preRes.Tier != TierRegexDegraded || preRes.Grammar != nil {
		t.Fatalf("pre-canceled Detect got tier=%d grammar=%+v, want degraded/nil", preRes.Tier, preRes.Grammar)
	}

	// Cancellation between candidates must decline Tier 3 rather than returning the first
	// candidate without evaluating the remaining tied candidates.
	betweenBase, betweenCancel := context.WithCancel(t.Context())
	defer betweenCancel()
	betweenCtx := &cancelOnNthDoneContext{
		Context:  betweenBase,
		cancel:   betweenCancel,
		cancelAt: 2, // 1st Done() is candidate 0 (javascript); 2nd Done() triggers on candidate 1.
	}
	betweenRes := Detect(betweenCtx, DetectReq{
		Filename:   "ambig.qqq",
		HeadSample: shared,
		Mode:       DepthDeep,
	})
	if betweenRes.Tier != TierRegexDegraded || betweenRes.Grammar != nil {
		t.Fatalf("between-candidate canceled Detect promoted partial winner: tier=%d grammar=%+v", betweenRes.Tier, betweenRes.Grammar)
	}

	// Verify candidate 0 actually scored above floor before cancellation, so
	// the between-candidate cancellation above is proving post-score discard.
	if conf, ok := parseConfidenceScore(t.Context(), cands[0], shared); !ok || conf < ParseConfidenceFloor {
		t.Fatalf("candidate %q did not score above floor: ok=%v conf=%v", cands[0], ok, conf)
	}
	if betweenCtx.Err() == nil {
		t.Fatalf("between-candidate context was never canceled (doneHits=%d)", betweenCtx.doneHits.Load())
	}
}

// typedScript returns lines of plain script, with typed of them spread between
// that only TypeScript reads.
func typedScript(typed, total int) []byte {
	var b strings.Builder
	for i := range total {
		if i%(total/typed) == 0 {
			fmt.Fprintf(&b, "let t%d: number = %d;\n", i, i)
		} else {
			fmt.Fprintf(&b, "function f%d() { return %d; }\n", i, i)
		}
	}
	return []byte(b.String())
}

func TestParseConfidenceTwoCandidatesClearWinnerVsCloseTie(t *testing.T) {
	// JavaScript reads all but the typed lines, so both languages stay above the
	// floor and only the distance between them decides.
	for _, tc := range []struct {
		name         string
		typed, total int
		want         string
	}{
		{"clear winner", 5, 100, "typescript"},
		{"winner by less than the tie distance", 1, 100, ""},
	} {
		sample := typedScript(tc.typed, tc.total)
		for _, name := range []string{"javascript", "typescript"} {
			if conf, ok := parseConfidenceScore(t.Context(), name, sample); !ok || conf < ParseConfidenceFloor {
				t.Fatalf("%s: %s scores %v (%v), want it above the floor", tc.name, name, conf, ok)
			}
		}
		res := Detect(t.Context(), DetectReq{Filename: "notes.qqq", HeadSample: sample, Mode: DepthDeep})
		got := ""
		if res.Grammar != nil {
			got = res.Grammar.Name
		}
		if got != tc.want {
			t.Fatalf("%s: Detect = (tier=%d grammar=%q), want %q", tc.name, res.Tier, got, tc.want)
		}
	}

	// Close result: two candidates both score >= ParseConfidenceFloor within
	// parseConfidenceTieE -> must decline to TierRegexDegraded.
	closeSample := []byte("function add(a, b) { return a + b; }\nconst total = add(1, 2);\n")
	cands := nominateParseCandidates(closeSample)
	aboveFloor := 0
	for _, name := range cands {
		if conf, ok := parseConfidenceScore(t.Context(), name, closeSample); ok && conf >= ParseConfidenceFloor {
			aboveFloor++
		}
	}
	if aboveFloor < 2 {
		t.Fatalf("expected >= 2 candidates above floor for close-tie fixture, got %d (%v)", aboveFloor, cands)
	}
	tieRes := Detect(t.Context(), DetectReq{
		Filename:   "notes.qqq",
		HeadSample: closeSample,
		Mode:       DepthDeep,
	})
	if tieRes.Tier != TierRegexDegraded || tieRes.Grammar != nil {
		t.Fatalf("close-tie Detect = (tier=%d grammar=%+v), want TierRegexDegraded/nil", tieRes.Tier, tieRes.Grammar)
	}
}

type cancelOnNthDoneContext struct {
	context.Context
	cancel   context.CancelFunc
	cancelAt int32
	doneHits atomic.Int32
}

func (c *cancelOnNthDoneContext) Done() <-chan struct{} {
	if c.doneHits.Add(1) >= c.cancelAt {
		c.cancel()
	}
	return c.Context.Done()
}
