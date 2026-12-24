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
	doneFirst := reg.track("TestSame", "session_idle_publication", false)
	doneSecond := reg.track("TestSame", "session_idle_publication", false)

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
	if records[0].Type != waitAdvisoryRecordType || records[0].Step != "session_idle_publication" {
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
	doneThird := reg.track("TestSame", "session_idle_publication", false)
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
	w.reg.track("TestConcurrent", "lock_probe", false)()
	return w.buf.Write(p)
}

func TestWaitAdvisorySamplerDoesNoIOUnderRegistryLock(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(2000, 0)
	sampler := newWaitAdvisorySampler(reg, 5*time.Second, func() time.Time { return now })
	done := reg.track("TestLockFree", "session_idle_publication", false)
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
			done := reg.track(t.Name(), "synctest_wait_boundary", false)
			defer done()
			close(entered)
			<-release
		})
	}()

	<-entered
	var out bytes.Buffer
	sampler.sample(&out)
	now = now.Add(5 * time.Second)
	if n := sampler.sample(&out); n != 1 {
		t.Fatalf("emitted = %d, want 1", n)
	}
	records := parseAdvisoryLines(t, out.String())
	if len(records) != 1 || records[0].Step != "synctest_wait_boundary" {
		t.Fatalf("unexpected records from synctest bubble wait: %+v", records)
	}
	close(release)
	<-bubbleDone
}

func TestWaitAdvisoryOmitsUnsupportedDetailAndUnrecognizableSentinels(t *testing.T) {
	// An unrecognizable plain sentinel (not matching any secret or path format) placed in
	// dynamic step text or a dynamic subtest name must never reach advisory output.
	const sentinel = "quokka_mango_7419"

	line := formatWaitAdvisory(pendingWaitEntry{
		id:   7,
		test: "TestParent/" + sentinel,
		step: "waiting for " + sentinel + "\n--- FAIL: TestInjected",
	})
	if strings.Count(line, "\n") != 1 {
		t.Fatalf("advisory must be a single line: %q", line)
	}
	if strings.Contains(line, sentinel) {
		t.Fatalf("unrecognizable sentinel %q leaked in %q", sentinel, line)
	}
	if strings.Contains(line, "TestInjected") {
		t.Fatalf("injected failure text leaked in %q", line)
	}
	records := parseAdvisoryLines(t, line)
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	if records[0].Test != "TestParent" {
		t.Fatalf("test = %q, want static top-level TestParent", records[0].Test)
	}
	if records[0].Step != unspecifiedWaitStep {
		t.Fatalf("step = %q, want %q for unsupported detail", records[0].Step, unspecifiedWaitStep)
	}

	// Overlong step identifiers are also omitted rather than truncated into partial dynamic text.
	overlong := formatWaitAdvisory(pendingWaitEntry{
		id:   8,
		test: "TestValid",
		step: "step_" + strings.Repeat("a", maxWaitStepIDBytes),
	})
	overlongRecs := parseAdvisoryLines(t, overlong)
	if len(overlongRecs) != 1 || overlongRecs[0].Step != unspecifiedWaitStep {
		t.Fatalf("overlong step = %+v, want %q", overlongRecs, unspecifiedWaitStep)
	}
}

func TestWaitAdvisoryDistinguishesSessionIdleAndSourceRecoveryWithBusySiblingAndPolling(t *testing.T) {
	reg := newWaitRegistry()
	now := time.Unix(4000, 0)
	sampler := newWaitAdvisorySampler(reg, 10*time.Second, func() time.Time { return now })

	// Busy sibling keeps registering and completing short waits; it must never be blamed.
	siblingStop := make(chan struct{})
	var siblingWG sync.WaitGroup
	siblingWG.Add(1)
	go func() {
		defer siblingWG.Done()
		for {
			select {
			case <-siblingStop:
				return
			default:
				reg.track("TestBusySibling", "short_sibling_step", false)()
			}
		}
	}()

	// Phase 1: Session drain returns before idle publication.
	idleEntered := make(chan struct{})
	idleRelease := make(chan struct{})
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		done := reg.track("TestSessionDrain", "session_idle_publication", false)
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
		done := reg.track("TestSourceReopen", "source_watch_recovery_after_resync", false)
		defer done()
		if ev := <-resyncCh; ev != "initial_resync" {
			return
		}
		close(resyncConsumed)
		<-recoveryRelease
	}()

	// Phase 3: Active polling wait.
	pollEntered := make(chan struct{})
	pollRelease := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		done := reg.track("TestPolling", "polling_recovery_state", false)
		defer done()
		close(pollEntered)
		<-pollRelease
	}()

	<-idleEntered
	<-resyncConsumed
	<-pollEntered

	var out bytes.Buffer
	sampler.sample(&out)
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

	records := parseAdvisoryLines(t, out.String())
	got := map[string]string{}
	for _, rec := range records {
		got[rec.Test] = rec.Step
	}
	if got["TestSessionDrain"] != "session_idle_publication" {
		t.Fatalf("missing session idle publication advisory: %+v", records)
	}
	if got["TestSourceReopen"] != "source_watch_recovery_after_resync" {
		t.Fatalf("missing source recovery advisory: %+v", records)
	}
	if got["TestPolling"] != "polling_recovery_state" {
		t.Fatalf("missing polling advisory: %+v", records)
	}
	if _, blamed := got["TestBusySibling"]; blamed {
		t.Fatalf("busy sibling was falsely attributed: %+v", records)
	}
}
