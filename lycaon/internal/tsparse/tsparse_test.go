package tsparse

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func pathologicalBash(lines int) []byte {
	return []byte("  log) printf '%s' x ;;\n" + strings.Repeat("  local va=\"${arr[@]:-}\"\n  if [[ -n \"${v}\" ]]; then printf '%s' \"${v}\"; fi\n", lines))
}

func TestParseOrdinarySource(t *testing.T) {
	for language, source := range map[string]string{
		"bash":  "echo hello\nls -la\n",
		"swift": "class Engine {\n    func doIt(a: Int) { log(a) }\n}\nfunc run(a: Int) { log(a) }\n",
	} {
		t.Run(language, func(t *testing.T) {
			entry := grammars.DetectLanguageByName(language)
			tree, err := Parse(context.Background(), entry.Language(), []byte(source), Analysis)
			testutil.FailErr(t, "parse ordinary source", err)
			defer tree.Release()
			if tree.ParseStoppedEarly() || tree.RootNode().HasError() {
				t.Fatalf("ordinary source: stop=%s errors=%v", tree.ParseStopReason(), tree.RootNode().HasError())
			}
		})
	}
}

func TestParseTimeoutRetainsDiagnosticsAndReleasesPartialTree(t *testing.T) {
	lang := grammars.DetectLanguageByName("bash").Language()
	src := pathologicalBash(160)
	tree, err := ParseWithin(context.Background(), lang, src, time.Microsecond)
	var failure *Failure
	if tree != nil || !errors.As(err, &failure) || failure.Reason != "timeout" {
		t.Fatalf("bounded parse: tree_present=%t error=%v", tree != nil, err)
	}
	if !failure.Incomplete() || failure.Language != "bash" || failure.SourceBytes != len(src) || failure.ParsedBytes > len(src) {
		t.Fatalf("missing parser diagnostics: %+v", failure)
	}
}

func TestParseCancellationAndDeadline(t *testing.T) {
	lang := grammars.DetectLanguageByName("bash").Language()
	for _, deadline := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		want := "canceled"
		if deadline {
			cancel()
			ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			want = "deadline"
		} else {
			cancel()
		}
		tree, err := ParseWithin(ctx, lang, pathologicalBash(160), time.Second)
		cancel()
		var failure *Failure
		if tree != nil || !errors.As(err, &failure) || failure.Reason != want || !errors.Is(err, ctx.Err()) {
			t.Fatalf("canceled parse: tree_present=%t error=%v", tree != nil, err)
		}
	}
}

type observingExternalScanner struct {
	inner gotreesitter.ExternalScanner

	midSentinel  string
	lateSentinel string

	entered atomic.Bool
	sawMid  atomic.Bool
	sawLate atomic.Bool

	pauseMid   bool
	pausedOnce atomic.Bool
	reachedMid chan struct{}
	resumeMid  chan struct{}
}

func (s *observingExternalScanner) Create() any {
	return s.inner.Create()
}

func (s *observingExternalScanner) Destroy(payload any) {
	s.inner.Destroy(payload)
}

func (s *observingExternalScanner) Serialize(payload any, buf []byte) int {
	return s.inner.Serialize(payload, buf)
}

func (s *observingExternalScanner) Deserialize(payload any, buf []byte) {
	s.inner.Deserialize(payload, buf)
}

func (s *observingExternalScanner) Scan(payload any, lexer *gotreesitter.ExternalLexer, validSymbols []bool) bool {
	s.entered.Store(true)
	if s.midSentinel != "" && lexer.HasPreviousBytes(s.midSentinel) {
		s.sawMid.Store(true)
		if s.pauseMid && s.pausedOnce.CompareAndSwap(false, true) {
			close(s.reachedMid)
			<-s.resumeMid
		}
	}
	if s.lateSentinel != "" && lexer.HasPreviousBytes(s.lateSentinel) {
		s.sawLate.Store(true)
	}
	return s.inner.Scan(payload, lexer, validSymbols)
}

func newPrivateBashWithScanner(t *testing.T, scanner *observingExternalScanner) *gotreesitter.Language {
	t.Helper()
	blob := grammars.BlobByName("bash")
	if len(blob) == 0 {
		t.Fatal("bash grammar blob unavailable")
	}
	lang, err := grammars.LoadLanguage("bash", blob)
	testutil.FailErr(t, "load private bash grammar", err)
	if lang.ExternalScanner == nil {
		t.Fatal("private bash grammar missing external scanner")
	}
	scanner.inner = lang.ExternalScanner
	lang.ExternalScanner = scanner
	return lang
}

func TestParseStopsWhenActiveRequestIsCanceled(t *testing.T) {
	const (
		midSentinel  = "MID_CANCEL_SENTINEL\n"
		lateSentinel = "LATE_CANCEL_SENTINEL\n"
	)
	block := strings.Repeat("echo ok\n", 200)
	src := []byte(
		block +
			"cat <<MID_CANCEL_SENTINEL\nbody_mid\nMID_CANCEL_SENTINEL\n" +
			strings.Repeat("echo mid\n", 400) +
			"cat <<LATE_CANCEL_SENTINEL\nbody_late\nLATE_CANCEL_SENTINEL\n" +
			block,
	)
	lateOffset := bytes.Index(src, []byte(lateSentinel))
	if lateOffset <= 0 {
		t.Fatal("missing late sentinel in fixture")
	}

	// Uninterrupted control: must hit both sentinels and return a complete tree.
	controlScanner := &observingExternalScanner{
		midSentinel:  midSentinel,
		lateSentinel: lateSentinel,
	}
	controlLang := newPrivateBashWithScanner(t, controlScanner)
	controlTree, err := ParseWithin(t.Context(), controlLang, src, 30*time.Second)
	testutil.FailErr(t, "uninterrupted bash parse", err)
	defer controlTree.Release()
	if controlTree.ParseStoppedEarly() || controlTree.RootNode().HasError() {
		t.Fatalf("uninterrupted control had errors or stopped early: stop=%s err=%v", controlTree.ParseStopReason(), controlTree.RootNode().HasError())
	}
	if !controlScanner.sawMid.Load() || !controlScanner.sawLate.Load() {
		t.Fatalf("uninterrupted control did not hit both scanner sentinels: mid=%v late=%v", controlScanner.sawMid.Load(), controlScanner.sawLate.Load())
	}

	// Pre-canceled control: must fail before entering the external scanner.
	preScanner := &observingExternalScanner{
		midSentinel:  midSentinel,
		lateSentinel: lateSentinel,
	}
	preLang := newPrivateBashWithScanner(t, preScanner)
	preCause := errors.New("pre-canceled parse cause")
	preCtx, preCancel := context.WithCancelCause(t.Context())
	preCancel(preCause)
	preTree, preErr := ParseWithin(preCtx, preLang, src, 30*time.Second)
	var preFailure *Failure
	if preTree != nil || !errors.As(preErr, &preFailure) || preFailure.Reason != "canceled" || !errors.Is(preErr, preCause) {
		t.Fatalf("pre-canceled parse: tree_present=%t error=%v", preTree != nil, preErr)
	}
	if preScanner.entered.Load() {
		t.Fatal("pre-canceled parse entered external scanner")
	}

	// Active cancellation: pause once at the middle sentinel, cancel with cause while paused,
	// wait for context.AfterFunc to set the parser's cancel flag, then resume.
	synctest.Test(t, func(t *testing.T) {
		activeScanner := &observingExternalScanner{
			midSentinel:  midSentinel,
			lateSentinel: lateSentinel,
			pauseMid:     true,
			reachedMid:   make(chan struct{}),
			resumeMid:    make(chan struct{}),
		}
		activeLang := newPrivateBashWithScanner(t, activeScanner)

		activeCause := errors.New("active cancellation cause")
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)

		type result struct {
			tree *gotreesitter.Tree
			err  error
		}
		done := make(chan result, 1)
		go func() {
			tree, err := ParseWithin(ctx, activeLang, src, 30*time.Second)
			done <- result{tree: tree, err: err}
		}()

		select {
		case <-activeScanner.reachedMid:
		case res := <-done:
			if res.tree != nil {
				res.tree.Release()
			}
			t.Fatalf("parse finished before reaching middle sentinel: tree=%t err=%v", res.tree != nil, res.err)
		}

		cancel(activeCause)
		// Let context.AfterFunc quiesce and set the parser cancellation flag while scanner is paused.
		synctest.Wait()
		close(activeScanner.resumeMid)

		res := <-done
		if res.tree != nil {
			res.tree.Release()
			t.Fatal("active cancellation returned a partial tree")
		}
		var failure *Failure
		if !errors.As(res.err, &failure) || failure.Reason != "canceled" || !failure.Incomplete() {
			t.Fatalf("active cancellation failure = %v, want incomplete canceled Failure", res.err)
		}
		if !errors.Is(res.err, context.Canceled) || !errors.Is(res.err, activeCause) {
			t.Fatalf("active cancellation lost context.Canceled or cause: %v", res.err)
		}
		if !activeScanner.sawMid.Load() {
			t.Fatal("active cancellation did not record middle sentinel")
		}
		if activeScanner.sawLate.Load() {
			t.Fatal("active cancellation failed to interrupt parse before late sentinel")
		}
		if failure.ParsedBytes >= lateOffset {
			t.Fatalf("active cancellation parsed bytes %d reached late sentinel offset %d", failure.ParsedBytes, lateOffset)
		}
	})
}

func TestParseStructuralExhaustionIsNotComplete(t *testing.T) {
	t.Setenv("GOT_PARSE_MEMORY_BUDGET_MB", "1")
	gotreesitter.ResetParseEnvConfigCacheForTests()
	defer gotreesitter.ResetParseEnvConfigCacheForTests()
	lang := grammars.DetectLanguageByName("go").Language()
	src := []byte("package p\nfunc f() {\n" + strings.Repeat("var x = 1\n", 20000) + "}\n")
	tree, err := ParseWithin(context.Background(), lang, src, 30*time.Second)
	if tree != nil {
		defer tree.Release()
	}
	var failure *Failure
	if tree != nil || !errors.As(err, &failure) || failure.Reason != "memory_budget" {
		t.Fatalf("resource exhaustion: tree_present=%t error=%v", tree != nil, err)
	}
	if !failure.Incomplete() || failure.SourceBytes != len(src) || failure.Language != "go" || failure.ResourceLimit != 1<<20 || failure.ResourceUnit != "bytes" {
		t.Fatalf("resource exhaustion lost its diagnostics: %+v", failure)
	}
}

func TestParseRejectsUnboundedTimeout(t *testing.T) {
	lang := grammars.DetectLanguageByName("go").Language()
	for _, timeout := range []time.Duration{0, -time.Second} {
		tree, err := ParseWithin(context.Background(), lang, []byte("package p\n"), timeout)
		var failure *Failure
		if tree != nil || !errors.As(err, &failure) || failure.Reason != "configuration" {
			t.Fatalf("invalid timeout: tree_present=%t error=%v", tree != nil, err)
		}
	}
}

func TestParseRetainsCancellationIdentityAndCause(t *testing.T) {
	lang := grammars.DetectLanguageByName("go").Language()
	cause := errors.New("worker execution stopped")
	canceled, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	expired, expire := context.WithDeadlineCause(context.Background(), time.Now().Add(-time.Second), cause)
	defer expire()
	for _, ctx := range []context.Context{canceled, expired} {
		tree, err := ParseWithin(ctx, lang, []byte("package p\n"), time.Second)
		if tree != nil || !errors.Is(err, ctx.Err()) || !errors.Is(err, cause) {
			t.Fatalf("cancellation lost its identity or cause: tree_present=%t error=%v", tree != nil, err)
		}
	}
}

func TestParseCountsScopedPerOperationConcurrently(t *testing.T) {
	lang := grammars.DetectLanguageByName("go").Language()
	src := []byte("package p\nfunc f() {}\n")

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(expected int) {
			defer wg.Done()
			operation := uuid.NewString()
			ctx := workcount.Operation(t.Context(), operation)
			for range expected {
				tree, err := Parse(ctx, lang, src, Analysis)
				if err != nil {
					t.Errorf("parse: %v", err)
					return
				}
				tree.Release()
			}
			if got := int(Parses.Count(ParseKey(operation, lang))); got != expected {
				t.Errorf("counted go parses = %d, want %d", got, expected)
			}
			if got := int(Parses.Count(ParseKey(operation, &gotreesitter.Language{Name: "python"}))); got != 0 {
				t.Errorf("counted python parses = %d, want 0", got)
			}
		}(worker + 1)
	}
	wg.Wait()
}

// endlessScanner reads on to the end of the text, first past the time limit.
type endlessScanner struct {
	wait func()
	read int
}

func (*endlessScanner) Create() any               { return nil }
func (*endlessScanner) Destroy(any)               {}
func (*endlessScanner) Serialize(any, []byte) int { return 0 }
func (*endlessScanner) Deserialize(any, []byte)   {}

func (s *endlessScanner) Scan(_ any, lexer *gotreesitter.ExternalLexer, _ []bool) bool {
	s.wait()
	for lexer.Lookahead() != 0 {
		lexer.Advance(false)
		s.read++
	}
	return false
}

// A grammar's own scanner cannot hold the caller past the limit.
func TestParseTimeoutEndsAScanner(t *testing.T) {
	lang, err := gotreesitter.LoadLanguage(grammars.BlobByName("python"))
	testutil.FailErr(t, "load the grammar", err)
	const timeout = 20 * time.Millisecond
	scanner := &endlessScanner{wait: func() { <-time.After(2 * timeout) }}
	lang.ExternalScanner = scanner
	src := []byte(strings.Repeat("a = 1\n", 1<<18))
	tree, err := ParseWithin(t.Context(), lang, src, timeout)
	var failure *Failure
	if tree != nil || !errors.As(err, &failure) || failure.Reason != "timeout" {
		t.Fatalf("scanner past the limit: tree_present=%t error=%v", tree != nil, err)
	}
	if scanner.read > len(src)/4 {
		t.Fatalf("the scanner read %d of %d bytes past the limit", scanner.read, len(src))
	}
}
