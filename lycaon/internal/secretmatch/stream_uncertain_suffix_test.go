package secretmatch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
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

func TestStreamUncertainSuffixCatalogAndEncodedAcrossBoundaries(t *testing.T) {
	t.Parallel()

	m := loadBundled(t)
	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}
	trackPolicy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}

	// 1. Catalog detector with keywordless rules (Bundled) uses the proven
	// conservative screenOverlap bound; narrow overlap verifies non-secret
	// output with NO newline advances past the overlap window without waiting
	// for a newline.
	m.SetScreenWindow(512, 96)
	longPrompt := strings.Repeat("a", 120) + " Continue? [y/N]: "
	var out bytes.Buffer
	resPrompt, err := m.ScreenBytes(t.Context(), strings.NewReader(longPrompt), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes non-newline prompt: %v", err)
	}
	if resPrompt.UncertainSuffixBytes != 96 {
		t.Fatalf("keywordless catalog non-newline prompt UncertainSuffixBytes = %d, want exact overlap bound 96", resPrompt.UncertainSuffixBytes)
	}

	// 2. Keyword-gated detector (hasKeywordlessRules == false):
	//    - non-secret interactive prompt with NO newline has UncertainSuffixBytes == 0!
	//    - split inside keyword ("AK" of "akia") holds back 2 bytes!
	//    - split after keyword ("AKIAQYJK5TXV") holds back the entire token!
	kwOnly := *m
	kwOnly.hasKeywordlessRules = false
	out.Reset()
	resKWPrompt, err := kwOnly.ScreenBytes(t.Context(), strings.NewReader("Continue? [y/N]: "), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes kw-only interactive prompt: %v", err)
	}
	if resKWPrompt.UncertainSuffixBytes != 0 {
		t.Fatalf("kw-only non-secret interactive prompt with no newline held %d bytes, want 0", resKWPrompt.UncertainSuffixBytes)
	}
	out.Reset()
	resKWPrefix, err := kwOnly.ScreenBytes(t.Context(), strings.NewReader("ready\nAK"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes keyword prefix: %v", err)
	}
	if resKWPrefix.UncertainSuffixBytes < 2 {
		t.Fatalf("catalog keyword prefix UncertainSuffixBytes = %d, want >= 2", resKWPrefix.UncertainSuffixBytes)
	}
	partialCatalog := "safe-line\nAKIAQYJK5TXV"
	out.Reset()
	res, err := kwOnly.ScreenBytes(t.Context(), strings.NewReader(partialCatalog), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes partial catalog: %v", err)
	}
	wantHold := len("AKIAQYJK5TXV")
	if res.UncertainSuffixBytes < wantHold {
		t.Fatalf("catalog partial UncertainSuffixBytes = %d, want >= %d", res.UncertainSuffixBytes, wantHold)
	}

	// 3. Unclosed multi-line PEM block MUST be held via detector keywords across newlines.
	partialPEM := "header\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n"
	out.Reset()
	resPEM, err := kwOnly.ScreenBytes(t.Context(), strings.NewReader(partialPEM), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes partial PEM: %v", err)
	}
	wantPEMHold := len("-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n")
	if resPEM.UncertainSuffixBytes < wantPEMHold {
		t.Fatalf("partial PEM UncertainSuffixBytes = %d, want >= %d", resPEM.UncertainSuffixBytes, wantPEMHold)
	}
}
