package testutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	waitForPollInterval     = 5 * time.Millisecond
	healthQuietSecondsEnv   = "PW_TEST_HEALTH_QUIET_SECONDS"
	healthSampleSecondsEnv  = "PW_TEST_HEALTH_SAMPLE_SECONDS"
	waitAdvisoryPrefix      = "wait advisory: "
	waitAdvisoryRecordType  = "wait_advisory"
	unknownWaitTest         = "unknown_test"
	maxWaitTestIDBytes      = 120
	minHealthSampleInterval = time.Millisecond
)

// WaitPhase identifies a deliberate static wait boundary for early advisory reporting.
// Ordinary free-form wait descriptions are used only for terminal SIGUSR1 diagnostics
// and never become advisory phase identifiers.
type WaitPhase string

const (
	WaitPhaseUnspecified                  WaitPhase = "unspecified_wait"
	WaitPhaseSessionIdlePublication       WaitPhase = "session_idle_publication"
	WaitPhaseSourceWatchRecoveryAfterSeed WaitPhase = "source_watch_recovery_after_resync"
)

var knownWaitPhases = map[WaitPhase]struct{}{
	WaitPhaseUnspecified:                  {},
	WaitPhaseSessionIdlePublication:       {},
	WaitPhaseSourceWatchRecoveryAfterSeed: {},
}

func resolveWaitPhase(phase WaitPhase) WaitPhase {
	if _, ok := knownWaitPhases[phase]; ok {
		return phase
	}
	return WaitPhaseUnspecified
}

// TrackWaitPhase registers a logical wait with a free-form terminal description and
// a deliberate fixed advisory phase. Unknown phases default to WaitPhaseUnspecified.
func TrackWaitPhase(t testing.TB, step string, phase WaitPhase) func() {
	t.Helper()
	return pendingWaits.track(t.Name(), step, phase, true)
}

// WaitFor polls cond until it holds. Like every wait here it ends only with the test:
// the run's backstop reports a wait that never finishes by its test and step.
func WaitFor(t testing.TB, step string, cond func() bool) {
	t.Helper()
	defer trackWait(t, step)()
	ticker := time.NewTicker(waitForPollInterval)
	defer ticker.Stop()
	for !cond() {
		select {
		case <-ticker.C:
		case <-t.Context().Done():
			t.Fatalf("%s: the test ended before the condition held", step)
		}
	}
}

// WaitForMutexWaiter returns once a goroutine waits for a mutex somewhere below
// the function whose stack line contains frame, for example "(*Store).Close(".
// It also returns when settled reports that the work ended without waiting.
func WaitForMutexWaiter(t testing.TB, step, frame string, settled func() bool) {
	t.Helper()
	buf := make([]byte, 1<<20)
	WaitFor(t, step, func() bool {
		if settled() {
			return true
		}
		n := runtime.Stack(buf, true)
		for n == len(buf) {
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		for _, goroutine := range strings.Split(string(buf[:n]), "\n\n") {
			state, _, _ := strings.Cut(goroutine, "\n")
			if strings.Contains(state, "[sync.Mutex.Lock") && strings.Contains(goroutine, frame) {
				return true
			}
		}
		return false
	})
}

// Receive returns the next channel value.
func Receive[T any](t testing.TB, step string, ch <-chan T) T {
	t.Helper()
	defer trackWait(t, step)()
	select {
	case value, ok := <-ch:
		if !ok {
			t.Fatalf("%s: channel closed before a value arrived", step)
		}
		return value
	case <-t.Context().Done():
		t.Fatalf("%s: the test ended before a value arrived", step)
		var zero T
		return zero
	}
}

// ErrNotStarted means the producer settled without entering the expected step.
var ErrNotStarted = errors.New("work settled before the expected step started")

// WaitForStart observes a handshake whose producer blocks until released by
// the caller. settled must include any work handed off to another goroutine.
func WaitForStart(t testing.TB, step string, started <-chan struct{}, settled <-chan error) error {
	t.Helper()
	defer trackWait(t, step)()
	select {
	case <-started:
		return nil
	case err := <-settled:
		if err == nil {
			err = ErrNotStarted
		}
		return fmt.Errorf("%s: %w", step, err)
	case <-t.Context().Done():
		return t.Context().Err()
	}
}

// AwaitClosed returns once ch closes or delivers a value.
func AwaitClosed[T any](t testing.TB, step string, ch <-chan T) {
	t.Helper()
	defer trackWait(t, step)()
	select {
	case <-ch:
	case <-t.Context().Done():
		t.Fatalf("%s: the test ended before the channel closed", step)
	}
}

type pendingWaitEntry struct {
	id    uint64
	test  string
	step  string
	phase WaitPhase
}

type waitRegistry struct {
	sync.Mutex
	next    uint64
	entries map[uint64]pendingWaitEntry
	// out is the test binary's stderr as a test goroutine sees it, read after
	// testing.M.Run has settled it.
	out io.Writer
}

func newWaitRegistry() *waitRegistry {
	return &waitRegistry{entries: map[uint64]pendingWaitEntry{}}
}

var pendingWaits = newWaitRegistry()

// track lists a wait as pending until the returned function runs. It performs no
// clock reads, goroutine spawns, timers, or IO so it stays safe inside synctest bubbles.
func (r *waitRegistry) track(testName, step string, phase WaitPhase, captureStderr bool) func() {
	r.Lock()
	if captureStderr && r.out == nil {
		r.out = os.Stderr
	}
	id := r.next
	r.next++
	r.entries[id] = pendingWaitEntry{id: id, test: testName, step: step, phase: resolveWaitPhase(phase)}
	r.Unlock()
	return func() {
		r.Lock()
		delete(r.entries, id)
		r.Unlock()
	}
}

func (r *waitRegistry) snapshot() []pendingWaitEntry {
	r.Lock()
	entries := make([]pendingWaitEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		entries = append(entries, entry)
	}
	r.Unlock()
	slices.SortFunc(entries, func(a, b pendingWaitEntry) int {
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	return entries
}

func (r *waitRegistry) output(fallback io.Writer) io.Writer {
	r.Lock()
	defer r.Unlock()
	if r.out == nil {
		return fallback
	}
	return r.out
}

// trackWait lists a wait as pending until the returned function runs.
func trackWait(t testing.TB, step string) func() {
	return pendingWaits.track(t.Name(), step, WaitPhaseUnspecified, true)
}

func pendingWaitsOutput(fallback io.Writer) io.Writer {
	return pendingWaits.output(fallback)
}

// writePendingWaits prints one line per wait in progress, oldest first. The runner's
// digest reads the "pending wait: <test>: <step>" form.
func writePendingWaits(w io.Writer) {
	entries := pendingWaits.snapshot()
	if len(entries) == 0 {
		fmt.Fprintln(w, "pending waits: none")
		return
	}
	for _, entry := range entries {
		fmt.Fprintf(w, "pending wait: %s: %s\n", entry.test, entry.step)
	}
}

// safeWaitTest returns the top-level Go test function identifier, omitting any
// dynamic subtest suffix after '/'. Unsupported names fall back to unknownWaitTest.
func safeWaitTest(raw string) string {
	base, _, _ := strings.Cut(raw, "/")
	if len(base) == 0 || len(base) > maxWaitTestIDBytes {
		return unknownWaitTest
	}
	first := base[0]
	if !((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z')) {
		return unknownWaitTest
	}
	for i := 1; i < len(base); i++ {
		c := base[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' {
			return unknownWaitTest
		}
	}
	return base
}

type waitAdvisoryRecord struct {
	Type string `json:"type"`
	ID   uint64 `json:"id"`
	Test string `json:"test"`
	Step string `json:"step"`
}

func formatWaitAdvisory(entry pendingWaitEntry) string {
	payload, err := json.Marshal(waitAdvisoryRecord{
		Type: waitAdvisoryRecordType,
		ID:   entry.id,
		Test: safeWaitTest(entry.test),
		Step: string(entry.phase),
	})
	if err != nil {
		return ""
	}
	return waitAdvisoryPrefix + string(payload) + "\n"
}

type trackedWait struct {
	firstSeen time.Time
	advised   bool
}

type waitAdvisorySampler struct {
	registry  *waitRegistry
	threshold time.Duration
	now       func() time.Time
	tracked   map[uint64]*trackedWait
}

func newWaitAdvisorySampler(registry *waitRegistry, threshold time.Duration, now func() time.Time) *waitAdvisorySampler {
	if now == nil {
		now = time.Now
	}
	return &waitAdvisorySampler{
		registry:  registry,
		threshold: threshold,
		now:       now,
		tracked:   map[uint64]*trackedWait{},
	}
}

// sample inspects live registrations outside the registry lock and emits one advisory
// line per still-live registration that has reached threshold on the observer's monotonic clock.
func (s *waitAdvisorySampler) sample(w io.Writer) int {
	if s == nil || s.threshold <= 0 || w == nil {
		return 0
	}
	entries := s.registry.snapshot()
	observed := s.now()
	live := make(map[uint64]struct{}, len(entries))
	for _, entry := range entries {
		live[entry.id] = struct{}{}
	}
	for id := range s.tracked {
		if _, ok := live[id]; !ok {
			delete(s.tracked, id)
		}
	}
	var due []pendingWaitEntry
	for _, entry := range entries {
		state, ok := s.tracked[entry.id]
		if !ok {
			s.tracked[entry.id] = &trackedWait{firstSeen: observed}
			continue
		}
		if !state.advised && observed.Sub(state.firstSeen) >= s.threshold {
			state.advised = true
			due = append(due, entry)
		}
	}
	for _, entry := range due {
		if line := formatWaitAdvisory(entry); line != "" {
			_, _ = io.WriteString(w, line)
		}
	}
	return len(due)
}

func parsePositiveSecondsEnv(name string) (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	nanos := seconds * float64(time.Second)
	if err != nil || math.IsNaN(nanos) || math.IsInf(nanos, 0) || nanos <= 0 || nanos >= 1<<63 {
		return 0, false
	}
	return time.Duration(nanos), true
}

func parseWaitAdvisoryConfig() (threshold, cadence time.Duration, enabled bool) {
	threshold, ok := parsePositiveSecondsEnv(healthQuietSecondsEnv)
	if !ok {
		return 0, 0, false
	}
	cadence, ok = parsePositiveSecondsEnv(healthSampleSecondsEnv)
	if !ok {
		return 0, 0, false
	}
	if cadence < minHealthSampleInterval {
		cadence = minHealthSampleInterval
	}
	return threshold, cadence, true
}
