package testutil

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func parseAdvisoryLines(t *testing.T, raw string) []waitAdvisoryRecord {
	t.Helper()
	var records []waitAdvisoryRecord
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, waitAdvisoryPrefix) {
			t.Fatalf("unexpected non-advisory line %q", line)
		}
		var rec waitAdvisoryRecord
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, waitAdvisoryPrefix)), &rec); err != nil {
			t.Fatalf("invalid advisory JSON %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func TestWaitAdvisorySamplerEmitsOncePerRegistrationIdentityAndResetsOnReregistration(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(1000, 0)
	sampler := newWaitAdvisorySampler(reg, 10*time.Second, func() time.Time { return now })

	var out bytes.Buffer
	doneFirst := reg.track("TestSame", "session idle disposition", WaitPhaseSessionIdlePublication, false)
	doneSecond := reg.track("TestSame", "session idle disposition", WaitPhaseSessionIdlePublication, false)

	// Initial sample records firstSeen without emitting.
	if n := sampler.sample(&out); n != 0 {
		t.Fatalf("first sample emitted %d, want 0", n)
	}

	// Sample before threshold emits nothing.
	now = now.Add(9 * time.Second)
	if n := sampler.sample(&out); n != 0 {
		t.Fatalf("pre-threshold sample emitted %d, want 0", n)
	}

	// Reaching threshold emits once per distinct registration identity, even with identical labels.
	now = now.Add(1 * time.Second)
	if n := sampler.sample(&out); n != 2 {
		t.Fatalf("threshold sample emitted %d, want 2", n)
	}
	records := parseAdvisoryLines(t, out.String())
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if records[0].ID == records[1].ID {
		t.Fatalf("duplicate registration IDs: %+v", records)
	}
	if records[0].Type != waitAdvisoryRecordType || records[0].Step != string(WaitPhaseSessionIdlePublication) {
		t.Fatalf("unexpected first record: %+v", records[0])
	}

	// Repeated samples while still live do not emit again.
	now = now.Add(30 * time.Second)
	if n := sampler.sample(&out); n != 0 {
		t.Fatalf("repeat sample emitted %d, want 0", n)
	}

	// Completing the first wait removes its state while the second remains suppressed.
	doneFirst()
	if n := sampler.sample(&out); n != 0 {
		t.Fatalf("post-completion sample emitted %d, want 0", n)
	}
	if len(sampler.tracked) != 1 {
		t.Fatalf("tracked count = %d, want 1 after completion", len(sampler.tracked))
	}

	// A new wait with the exact same label is a new episode.
	out.Reset()
	doneThird := reg.track("TestSame", "session idle disposition", WaitPhaseSessionIdlePublication, false)
	defer doneThird()
	defer doneSecond()
	if n := sampler.sample(&out); n != 0 {
		t.Fatalf("new episode initial sample emitted %d, want 0", n)
	}
	now = now.Add(10 * time.Second)
	if n := sampler.sample(&out); n != 1 {
		t.Fatalf("new episode threshold sample emitted %d, want 1", n)
	}
	episode := parseAdvisoryLines(t, out.String())
	if len(episode) != 1 || episode[0].ID == records[0].ID || episode[0].ID == records[1].ID {
		t.Fatalf("new episode did not get a fresh registration id: %+v", episode)
	}
}

type lockProbingWriter struct {
	reg *waitRegistry
	buf bytes.Buffer
}

func (w *lockProbingWriter) Write(p []byte) (int, error) {
	// If sample() held the registry lock during IO, this would deadlock.
	w.reg.track("TestConcurrent", "lock probe", WaitPhaseUnspecified, false)()
	return w.buf.Write(p)
}

func TestWaitAdvisorySamplerDoesNoIOUnderRegistryLock(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(2000, 0)
	sampler := newWaitAdvisorySampler(reg, 5*time.Second, func() time.Time { return now })
	done := reg.track("TestLockFree", "session idle disposition", WaitPhaseSessionIdlePublication, false)
	defer done()

	writer := &lockProbingWriter{reg: reg}
	sampler.sample(writer)
	now = now.Add(5 * time.Second)
	if n := sampler.sample(writer); n != 1 {
		t.Fatalf("emitted = %d, want 1", n)
	}
	if !strings.Contains(writer.buf.String(), `"step":"session_idle_publication"`) {
		t.Fatalf("missing advisory output: %q", writer.buf.String())
	}
}

func TestWaitTrackingStaysOutsideSynctestBubbles(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(3000, 0)
	sampler := newWaitAdvisorySampler(reg, 5*time.Second, func() time.Time { return now })

	entered := make(chan struct{})
	release := make(chan struct{})
	bubbleDone := make(chan struct{})

	go func() {
		defer close(bubbleDone)
		synctest.Test(t, func(t *testing.T) {
			done := reg.track(t.Name(), "synctest wait boundary", WaitPhaseSourceWatchRecoveryAfterSeed, false)
			defer done()
			close(entered)
			<-release
		})
	}()
	defer func() {
		close(release)
		<-bubbleDone
	}()

	<-entered
	var out bytes.Buffer
	sampler.sample(&out)
	now = now.Add(5 * time.Second)
	if n := sampler.sample(&out); n != 1 {
		t.Fatalf("emitted = %d, want 1", n)
	}
	records := parseAdvisoryLines(t, out.String())
	if len(records) != 1 || records[0].Step != string(WaitPhaseSourceWatchRecoveryAfterSeed) {
		t.Fatalf("unexpected records from synctest bubble wait: %+v", records)
	}
}

func TestWaitAdvisoryOmitsIdentifierShapedSecretsAndFreeFormDescriptions(t *testing.T) {
	// A single lowercase identifier-shaped secret in a free-form wait description,
	// a dynamic subtest name, or an unregistered WaitPhase cast must never reach advisory output.
	const secretWord = "secretwordcanary"

	reg := newWaitRegistry()
	doneFree := reg.track("TestParent/"+secretWord, secretWord, WaitPhaseUnspecified, false)
	defer doneFree()
	doneCast := reg.track("TestParent/"+secretWord, secretWord, WaitPhase(secretWord), false)
	defer doneCast()

	entries := reg.snapshot()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	for _, entry := range entries {
		line := formatWaitAdvisory(entry)
		if strings.Count(line, "\n") != 1 {
			t.Fatalf("advisory must be a single line: %q", line)
		}
		if strings.Contains(line, secretWord) {
			t.Fatalf("identifier-shaped secret %q leaked in %q", secretWord, line)
		}
		records := parseAdvisoryLines(t, line)
		if len(records) != 1 {
			t.Fatalf("records = %d, want 1", len(records))
		}
		if records[0].Test != "TestParent" {
			t.Fatalf("test = %q, want static top-level TestParent", records[0].Test)
		}
		if records[0].Step != string(WaitPhaseUnspecified) {
			t.Fatalf("step = %q, want %q", records[0].Step, WaitPhaseUnspecified)
		}
	}
}

func TestWaitAdvisoryDistinguishesSessionIdleAndSourceRecoveryWithBusySiblingAndPolling(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(4000, 0)
	sampler := newWaitAdvisorySampler(reg, 10*time.Second, func() time.Time { return now })

	// Busy sibling completes its first short wait and enters a fresh one between samples;
	// because each registration is a distinct short episode, it must never be blamed.
	siblingFirstEntered := make(chan struct{})
	siblingAdvance := make(chan struct{})
	siblingSecondEntered := make(chan struct{})
	siblingStop := make(chan struct{})
	var siblingWG sync.WaitGroup
	siblingWG.Add(1)
	go func() {
		defer siblingWG.Done()
		doneFirst := reg.track("TestBusySibling", "short sibling step", WaitPhaseUnspecified, false)
		close(siblingFirstEntered)
		<-siblingAdvance
		doneFirst()
		doneSecond := reg.track("TestBusySibling", "short sibling step", WaitPhaseUnspecified, false)
		close(siblingSecondEntered)
		<-siblingStop
		doneSecond()
	}()

	// Phase 1: Session drain returns before idle publication.
	idleEntered := make(chan struct{})
	idleRelease := make(chan struct{})
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		done := reg.track("TestSessionDrain", "session idle disposition", WaitPhaseSessionIdlePublication, false)
		defer done()
		close(idleEntered)
		<-idleRelease
	}()

	// Phase 2: Source reopen consumes an initial resync while still awaiting recovery.
	resyncCh := make(chan string, 1)
	resyncCh <- "initial_resync"
	resyncConsumed := make(chan struct{})
	recoveryRelease := make(chan struct{})
	recoveryDone := make(chan struct{})
	go func() {
		defer close(recoveryDone)
		done := reg.track("TestSourceReopen", "source watch recovery after resync", WaitPhaseSourceWatchRecoveryAfterSeed, false)
		defer done()
		if ev := <-resyncCh; ev != "initial_resync" {
			return
		}
		close(resyncConsumed)
		<-recoveryRelease
	}()

	// Phase 3: Ordinary free-form polling wait defaults to generic unspecified_wait.
	pollEntered := make(chan struct{})
	pollRelease := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		done := reg.track("TestPolling", "secretwordcanary", WaitPhaseUnspecified, false)
		defer done()
		close(pollEntered)
		<-pollRelease
	}()

	<-siblingFirstEntered
	<-idleEntered
	<-resyncConsumed
	<-pollEntered

	var out bytes.Buffer
	sampler.sample(&out)
	// Let the busy sibling finish its first short wait and enter a fresh episode before the next sample.
	close(siblingAdvance)
	<-siblingSecondEntered
	now = now.Add(10 * time.Second)
	sampler.sample(&out)

	close(siblingStop)
	close(idleRelease)
	close(recoveryRelease)
	close(pollRelease)
	siblingWG.Wait()
	<-idleDone
	<-recoveryDone
	<-pollDone

	if strings.Contains(out.String(), "secretwordcanary") {
		t.Fatalf("identifier-shaped free-form wait text leaked: %q", out.String())
	}
	records := parseAdvisoryLines(t, out.String())
	got := map[string]string{}
	for _, rec := range records {
		got[rec.Test] = rec.Step
	}
	if got["TestSessionDrain"] != string(WaitPhaseSessionIdlePublication) {
		t.Fatalf("missing session idle publication advisory: %+v", records)
	}
	if got["TestSourceReopen"] != string(WaitPhaseSourceWatchRecoveryAfterSeed) {
		t.Fatalf("missing source recovery advisory: %+v", records)
	}
	if got["TestPolling"] != string(WaitPhaseUnspecified) {
		t.Fatalf("ordinary free-form wait should default to unspecified_wait: %+v", records)
	}
	if _, blamed := got["TestBusySibling"]; blamed {
		t.Fatalf("busy sibling was falsely attributed: %+v", records)
	}
}
