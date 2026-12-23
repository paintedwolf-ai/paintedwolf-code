package secretmatch

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
)

func TestStreamUncertainSuffixLinearBoundedAndCancelable(t *testing.T) {
	// 30 KiB repeated-prefix secret (non-base64 '!' avoids echo-decoding work)
	// with a 16 KiB matching suffix input: quadratic prefix checking would take
	// ~134M comparisons; linear KMP completes in O(m + tailLen) (~46.4K ops).
	repeated := strings.Repeat("!", 30000) + "Z"
	matcher := &Matcher{}
	matcher.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{{
			Secret:         repeated,
			RuleID:         ManagedRuleID,
			Title:          ManagedRuleTitle,
			Source:         SourceRememberedMatch,
			NonDisclosable: true,
			Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}",
		}}
	})

	input := "benign\n" + strings.Repeat("!", 16383)
	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}

	var out bytes.Buffer
	trackPolicy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}
	res, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes repeated-prefix failed: %v", err)
	}
	if res.UncertainSuffixBytes != 16383 {
		t.Fatalf("UncertainSuffixBytes = %d, want 16383", res.UncertainSuffixBytes)
	}

	// Nonmatching suffix resolves safely with UncertainSuffixBytes == 0:
	// - with ManagedEchoes=false, trailing 'X' is not a needle prefix.
	// - with ManagedEchoes=true, a non-base64 terminator (' ') resolves to 0
	//   while a trailing base64 character ('X') is held without an arbitrary floor.
	out.Reset()
	resNonMatchNoEcho, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input+"X"), &out, "capture.process", StreamPolicy{TrackUncertainSuffix: true}, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes nonmatch (no echo) failed: %v", err)
	}
	if resNonMatchNoEcho.UncertainSuffixBytes != 0 {
		t.Fatalf("nonmatching suffix (no echo) UncertainSuffixBytes = %d, want 0", resNonMatchNoEcho.UncertainSuffixBytes)
	}
	out.Reset()
	resNonMatch, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input+" "), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes nonmatch failed: %v", err)
	}
	if resNonMatch.UncertainSuffixBytes != 0 {
		t.Fatalf("nonmatching suffix UncertainSuffixBytes = %d, want 0", resNonMatch.UncertainSuffixBytes)
	}
	out.Reset()
	resB64Single, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input+"X"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes single b64 byte failed: %v", err)
	}
	if resB64Single.UncertainSuffixBytes != 1 {
		t.Fatalf("single trailing b64 byte with ManagedEchoes=true UncertainSuffixBytes = %d, want 1", resB64Single.UncertainSuffixBytes)
	}

	// Tight DetectorWork limit (above base screening ~16.4K but below KMP suffix
	// work ~46.4K) fails closed with *StreamLimitError when TrackUncertainSuffix
	// is enabled, while unrelated callers (TrackUncertainSuffix=false) succeed.
	tight := bounds
	tight.DetectorWork = 30000
	out.Reset()
	_, err = matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", trackPolicy, tight, nil, nil, nil)
	var limErr *StreamLimitError
	if !errors.As(err, &limErr) {
		t.Fatalf("expected *StreamLimitError under tight DetectorWork, got %v", err)
	}

	// Unrelated callers (TrackUncertainSuffix=false) must NOT consume budget or fail under the same tight limit.
	out.Reset()
	resDefault, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", StreamPolicy{ManagedEchoes: true}, tight, nil, nil, nil)
	if err != nil {
		t.Fatalf("unrelated caller without TrackUncertainSuffix failed under tight DetectorWork: %v", err)
	}
	if resDefault.UncertainSuffixBytes != 0 {
		t.Fatalf("unrelated caller UncertainSuffixBytes = %d, want 0", resDefault.UncertainSuffixBytes)
	}

	// Canceled context fails closed with context.Canceled.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	out.Reset()
	_, err = matcher.ScreenBytes(cancelCtx, strings.NewReader(input), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func compiledTestMatcher(t *testing.T, ruleID, pattern string, keywords []string, maxDecodeDepth int) *Matcher {
	t.Helper()
	re := regexp.MustCompile(pattern)
	folded := make([]string, len(keywords))
	kwSet := make(map[string]struct{}, len(keywords))
	for i, kw := range keywords {
		folded[i] = gconfig.FoldKeyword(kw)
		kwSet[folded[i]] = struct{}{}
	}
	cfg := gconfig.Config{
		Rules: map[string]gconfig.Rule{
			ruleID: {
				RuleID:      ruleID,
				Description: ruleID,
				Regex:       re,
				Keywords:    folded,
			},
		},
		OrderedRules: []string{ruleID},
		Keywords:     kwSet,
	}
	det := detect.NewDetector(cfg)
	det.MaxDecodeDepth = maxDecodeDepth
	lits, nonPrefix := extractDetectorPrefixGate(cfg, det.MaxDecodeDepth)
	return &Matcher{
		detector:               det,
		detectorPrefixLiterals: lits,
		hasNonPrefixRules:      nonPrefix,
		titles:                 map[string]string{ruleID: ruleID},
		severities:             map[string]string{ruleID: "high"},
		screenCache:            newScreenCache(screenCacheBudgetBytes),
	}
}

func TestStreamUncertainSuffixCompiledRulesAndDefaultCatalog(t *testing.T) {
	t.Parallel()

	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}
	trackPolicy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}

	// 1. Real default catalog (Bundled): contains non-prefix/contains-gated rules
	// and MaxDecodeDepth=2, so streaming uncertainty MUST fail closed to
	// min(len(body), screenOverlap()). A short benign prompt without newline is
	// therefore retained as uncertain until more bytes arrive or EOF finalizes it.
	bundled := loadBundled(t)
	if !bundled.hasNonPrefixRules {
		t.Fatal("expected real bundled catalog to report hasNonPrefixRules=true")
	}
	shortPrompt := "Continue? [y/N]: "
	var out bytes.Buffer
	resShort, err := bundled.ScreenBytes(t.Context(), strings.NewReader(shortPrompt), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes bundled short prompt: %v", err)
	}
	if resShort.UncertainSuffixBytes != len(shortPrompt) {
		t.Fatalf("bundled short prompt UncertainSuffixBytes = %d, want %d (fail-closed conservative bound)", resShort.UncertainSuffixBytes, len(shortPrompt))
	}
	// Longer benign output with no newline advances past screenOverlap().
	bundled.SetScreenWindow(512, 96)
	longPrompt := strings.Repeat("a", 120) + shortPrompt
	out.Reset()
	resLong, err := bundled.ScreenBytes(t.Context(), strings.NewReader(longPrompt), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes bundled long non-newline prompt: %v", err)
	}
	if resLong.UncertainSuffixBytes != 96 {
		t.Fatalf("bundled long non-newline prompt UncertainSuffixBytes = %d, want exact overlap bound 96", resLong.UncertainSuffixBytes)
	}

	// 2. Compiled rule with a required literal INSIDE/AFTER sensitive bytes
	// (contains-gated, not prefix-gated): holding only from the literal or a
	// partial literal would leak earlier sensitive bytes before the literal
	// arrives. extractDetectorPrefixGate MUST classify this as hasNonPrefixRules
	// and hold the sensitive prefix across splits before AND through the literal.
	containsMatcher := compiledTestMatcher(t, "synth-interior-literal", `[A-Za-z0-9]{12}_TAILMARK_[A-Za-z0-9]{8}`, []string{"_tailmark_"}, 0)
	if !containsMatcher.hasNonPrefixRules {
		t.Fatal("expected contains-gated rule with interior literal to set hasNonPrefixRules=true")
	}
	containsMatcher.SetScreenWindow(512, 96)
	secretVal := "AbCdEf123456_TAILMARK_9876ZyXw"
	splits := []struct {
		name  string
		chunk string
	}{
		{"before_literal", "safe-prefix\n" + secretVal[:10]},
		{"into_literal", "safe-prefix\n" + secretVal[:16]},
		{"past_literal_incomplete_tail", "safe-prefix\n" + secretVal[:25]},
	}
	for _, tc := range splits {
		out.Reset()
		res, err := containsMatcher.ScreenBytes(t.Context(), strings.NewReader(tc.chunk), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s ScreenBytes failed: %v", tc.name, err)
		}
		visible := out.String()[:len(out.String())-res.UncertainSuffixBytes]
		if strings.Contains(visible, "AbCdEf") {
			t.Fatalf("%s leaked sensitive bytes before interior literal: visible=%q uncertain=%d", tc.name, visible, res.UncertainSuffixBytes)
		}
	}
	// Complete value is redacted cleanly on finalization.
	out.Reset()
	resFull, err := containsMatcher.ScreenBytes(t.Context(), strings.NewReader("safe-prefix\n"+secretVal+"\n"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("contains rule full ScreenBytes failed: %v", err)
	}
	if strings.Contains(out.String(), "AbCdEf123456") || strings.Contains(out.String(), "9876ZyXw") || !resFull.Redacted {
		t.Fatalf("contains rule failed to redact complete secret: redacted=%t out=%q", resFull.Redacted, out.String())
	}

	// 3. Compiled strictly prefix-gated rule with MaxDecodeDepth=0:
	//    - non-secret interactive prompt with no newline certifies immediately (0 held)
	//    - split inside prefix ("PWP") holds >= 3 bytes
	//    - split after prefix ("PWPREFIX_12345") holds entire partial token
	prefixMatcher := compiledTestMatcher(t, "synth-prefix-literal", `PWPREFIX_[A-Za-z0-9]{16}`, []string{"pwprefix_"}, 0)
	if prefixMatcher.hasNonPrefixRules {
		t.Fatal("expected strictly prefix-gated rule with MaxDecodeDepth=0 to set hasNonPrefixRules=false")
	}
	out.Reset()
	resKWPrompt, err := prefixMatcher.ScreenBytes(t.Context(), strings.NewReader(shortPrompt), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes prefix-gated interactive prompt: %v", err)
	}
	if resKWPrompt.UncertainSuffixBytes != 0 {
		t.Fatalf("prefix-gated non-secret interactive prompt held %d bytes, want 0", resKWPrompt.UncertainSuffixBytes)
	}
	out.Reset()
	resKWPrefix, err := prefixMatcher.ScreenBytes(t.Context(), strings.NewReader("ready\nPWP"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes prefix partial: %v", err)
	}
	if resKWPrefix.UncertainSuffixBytes < 3 {
		t.Fatalf("prefix partial UncertainSuffixBytes = %d, want >= 3", resKWPrefix.UncertainSuffixBytes)
	}
	partialToken := "safe-line\nPWPREFIX_12345"
	out.Reset()
	resToken, err := prefixMatcher.ScreenBytes(t.Context(), strings.NewReader(partialToken), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes partial token: %v", err)
	}
	wantHold := len("PWPREFIX_12345")
	if resToken.UncertainSuffixBytes < wantHold {
		t.Fatalf("partial token UncertainSuffixBytes = %d, want >= %d", resToken.UncertainSuffixBytes, wantHold)
	}
	// Enabling MaxDecodeDepth > 0 on the same prefix-gated rule must fail closed.
	decodedMatcher := compiledTestMatcher(t, "synth-prefix-literal", `PWPREFIX_[A-Za-z0-9]{16}`, []string{"pwprefix_"}, 2)
	if !decodedMatcher.hasNonPrefixRules {
		t.Fatal("expected MaxDecodeDepth=2 to fail closed with hasNonPrefixRules=true")
	}
}

func TestStreamUncertainSuffixOverlappingInnerMatchHoldsOuterPrefix(t *testing.T) {
	t.Parallel()

	innerSecret := "INNER_SECRET_9876543210"
	outerSecret := "OUTER_PREFIX_" + innerSecret + "_OUTER_SUFFIX"
	earlierSecret := "EARLIER_SECRET_1234567890"

	matcher := &Matcher{}
	matcher.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{
			{
				Secret:         outerSecret,
				RuleID:         ManagedRuleID,
				Title:          ManagedRuleTitle,
				Source:         SourceRememberedMatch,
				NonDisclosable: true,
				Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a160}}",
			},
			{
				Secret:         innerSecret,
				RuleID:         ManagedRuleID,
				Title:          ManagedRuleTitle,
				Source:         SourceRememberedMatch,
				NonDisclosable: true,
				Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a161}}",
			},
			{
				Secret:         earlierSecret,
				RuleID:         ManagedRuleID,
				Title:          ManagedRuleTitle,
				Source:         SourceRememberedMatch,
				NonDisclosable: true,
				Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a162}}",
			},
		}
	})

	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}
	policy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}

	// Gen 1 ends immediately after innerSecret (which matches and is redacted)
	// while outerSecret is still partial. Preceding "OUTER_PREFIX_" MUST NOT be
	// released as visible even though innerSecret's hit reached streamEnd.
	gen1Input := "head=" + earlierSecret + "\nsafe-mid\nOUTER_PREFIX_" + innerSecret
	var out bytes.Buffer
	var spans []StreamSpan
	res1, err := matcher.ScreenBytes(t.Context(), strings.NewReader(gen1Input), &out, "capture.process", policy, bounds, nil, nil, func(_ context.Context, sp StreamSpan) error {
		spans = append(spans, sp)
		return nil
	})
	if err != nil {
		t.Fatalf("gen1 ScreenBytes failed: %v", err)
	}
	if !res1.Redacted || len(spans) < 2 {
		t.Fatalf("expected earlier and inner secrets redacted with spans, redacted=%t spans=%+v", res1.Redacted, spans)
	}
	rendered1 := out.String()
	visibleLen1 := len(rendered1) - res1.UncertainSuffixBytes
	if visibleLen1 < 0 || visibleLen1 > len(rendered1) {
		t.Fatalf("invalid visibleLen1=%d for rendered len=%d uncertain=%d", visibleLen1, len(rendered1), res1.UncertainSuffixBytes)
	}
	visible1 := rendered1[:visibleLen1]
	if strings.Contains(visible1, "OUTER_PREFIX_") || strings.Contains(visible1, innerSecret) || strings.Contains(visible1, earlierSecret) {
		t.Fatalf("gen1 exposed outer prefix or secret in visible output: visible=%q rendered=%q uncertain=%d", visible1, rendered1, res1.UncertainSuffixBytes)
	}
	if !strings.HasSuffix(visible1, "\nsafe-mid\n") {
		t.Fatalf("gen1 visible output did not stop cleanly before OUTER_PREFIX_: visible=%q", visible1)
	}

	// Gen 2 completes outerSecret: entire outerSecret is redacted with no leak.
	out.Reset()
	gen2Input := gen1Input + "_OUTER_SUFFIX\n"
	res2, err := matcher.ScreenBytes(t.Context(), strings.NewReader(gen2Input), &out, "capture.process", policy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("gen2 ScreenBytes failed: %v", err)
	}
	rendered2 := out.String()
	if !res2.Redacted || strings.Contains(rendered2, "OUTER_PREFIX_") || strings.Contains(rendered2, innerSecret) || strings.Contains(rendered2, "_OUTER_SUFFIX") {
		t.Fatalf("gen2 failed to redact complete outer secret: rendered=%q", rendered2)
	}
}
