package confine

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/workcount"
)

const (
	// refusalTagBytes is the random tag length each action's deny rules carry.
	refusalTagBytes = 16
	// maxActionRefusals bounds the distinct refusals one action lists.
	maxActionRefusals = 32
	// maxOmittedRefusals bounds the distinct refusals held past the listed ones.
	maxOmittedRefusals = 1024
	// refusalSettleTimeout bounds the wait for an action's last reports.
	refusalSettleTimeout = 2 * time.Second
	// refusalReadyInterval spaces the markers that prove the stream is live.
	refusalReadyInterval = 250 * time.Millisecond
	// refusalStreamFailures caps consecutive starts that fail to become live.
	refusalStreamFailures = 3
	// refusalRestartDelay spaces restarts of a stream that had been live.
	refusalRestartDelay = time.Second
)

// refusalSource is the platform's stream of kernel sandbox reports.
type refusalSource interface {
	// open starts a stream of ndjson log events. wait reaps the stream after
	// its reader ends and reports why it ended.
	open(ctx context.Context, selfPID int) (stream io.ReadCloser, wait func() error, err error)
	// mark writes message where the stream's predicate admits it; it proves
	// the stream is connected.
	mark(message string)
	// probe emits a tagged kernel refusal as a stream-ordering barrier.
	probe(ctx context.Context, tag string) error
}

type watchState int

const (
	watchOff watchState = iota
	watchStarting
	watchLive
	watchUnavailable
)

// refusalProbe remains owned by the stream until settlement returns.
type refusalProbe struct {
	arrived  chan struct{}
	cancel   context.CancelFunc
	reported bool
}

// refusalWatchT routes tagged kernel reports to their actions.
type refusalWatchT struct {
	mu     sync.Mutex
	source refusalSource
	state  watchState
	reason string
	feeds  map[string]*refusalFeed
	// lineages attribute reports whose tags were truncated.
	lineages map[string]*refusalFeed
	// probes includes reported barriers whose subprocess has not returned.
	probes map[string]*refusalProbe
	ready  string
	cancel context.CancelFunc
	done   chan struct{}
	// supervised marks refusals reported by each launch's supervisor rather
	// than read from a kernel stream.
	supervised bool
}

var refusalWatch = &refusalWatchT{
	feeds:    map[string]*refusalFeed{},
	lineages: map[string]*refusalFeed{},
	probes:   map[string]*refusalProbe{},
}

// StartRefusalWatch begins reading the kernel's sandbox reports. Actions bound
// before the stream is live report an incomplete witness; a host that cannot
// read the reports gives every action an unavailable one. Where each launch's
// supervisor reports instead, the watch is live at once.
func StartRefusalWatch(ctx context.Context, stateRoot string, custody ProcessCustody) {
	if supervisedRefusalReports() {
		refusalWatch.startSupervised()
		return
	}
	refusalWatch.start(ctx, newRefusalSource(stateRoot, custody))
}

// ProcessCustody is what the executor does for a child of the watch.
type ProcessCustody struct {
	// Track registers a child that must not outlive the engine, even when the
	// engine dies outright; the returned func forgets it once it has exited.
	Track func(pid int) (forget func())
	// End ends a child of an earlier engine and fails unless it has ended.
	End func(osprocess.Incarnation) error
}

// startSupervised marks the watch live for launch-reported refusals.
func (w *refusalWatchT) startSupervised() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state, w.reason, w.supervised = watchLive, "", true
}

// StopRefusalWatch preserves collected reports and degrades active witnesses.
func StopRefusalWatch() {
	refusalWatch.stop()
}

func (w *refusalWatchT) start(parent context.Context, source refusalSource) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == watchStarting || w.state == watchLive {
		return
	}
	if source == nil {
		w.state, w.reason = watchUnavailable, "this platform reports no sandbox refusals"
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	w.source, w.state, w.reason = source, watchStarting, ""
	w.cancel, w.done = cancel, make(chan struct{})
	go w.run(ctx, source, w.done)
}

func (w *refusalWatchT) stop() {
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel, w.done = nil, nil
	if w.state != watchUnavailable {
		w.state = watchOff
	}
	w.supervised = false
	w.degradeLocked()
	w.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (w *refusalWatchT) run(ctx context.Context, source refusalSource, done chan struct{}) {
	defer close(done)
	failures := 0
	for ctx.Err() == nil {
		wentLive, err := w.stream(ctx, source)
		if ctx.Err() != nil {
			return
		}
		w.mu.Lock()
		w.state = watchStarting
		w.degradeLocked()
		w.mu.Unlock()
		if wentLive {
			failures = 0
		} else if failures++; failures >= refusalStreamFailures {
			w.giveUp(err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(refusalRestartDelay):
		}
	}
}

func (w *refusalWatchT) stream(ctx context.Context, source refusalSource) (wentLive bool, err error) {
	selfPID := os.Getpid()
	reader, wait, err := source.open(ctx, selfPID)
	if err != nil {
		return false, err
	}
	streamCtx, stopReady := context.WithCancel(ctx)
	defer stopReady()
	ready := newRefusalNonce()
	w.mu.Lock()
	w.ready = ready
	w.mu.Unlock()
	go w.announceReady(streamCtx, source, ready)

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line, ok := parseStreamLine(scanner.Bytes(), selfPID)
		if !ok {
			continue
		}
		if w.deliver(line) {
			wentLive = true
			stopReady()
		}
	}
	_ = reader.Close()
	return wentLive, errors.Join(scanner.Err(), wait())
}

// announceReady repeats a marker until the stream echoes it.
func (w *refusalWatchT) announceReady(ctx context.Context, source refusalSource, nonce string) {
	ticker := time.NewTicker(refusalReadyInterval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("confine.refusalWatchT.announceReady", refusalReadyInterval)
	defer tick.Stop()
	for {
		source.mark(refusalMarkPrefix + nonce)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick.Wake()
		}
	}
}

// deliver routes one stream line and reports whether it made the stream live.
func (w *refusalWatchT) deliver(line streamLine) (becameLive bool) {
	w.mu.Lock()
	switch {
	case line.lost:
		w.degradeLocked()
	case line.mark != "":
		if line.mark == w.ready {
			becameLive = w.state != watchLive
			w.state = watchLive
		}
	case line.listen.Port != 0:
		feed := w.feeds[line.listen.Tag]
		w.mu.Unlock()
		if feed != nil {
			feed.listens(line.listen.Port)
		}
		return false
	default:
		if probe, ok := w.probes[line.refusal.Tag]; ok {
			if !probe.reported {
				probe.reported = true
				close(probe.arrived)
			}
			break
		}
		feed := w.feeds[line.refusal.Tag]
		w.mu.Unlock()
		if line.refusal.Tag == "" {
			var known bool
			if feed, known = w.feedOfProcess(line.refusal.PID); !known {
				if line.refusal.Operation != forbiddenSandboxReinitOp {
					w.loseUnattributed(line.refusal.PID)
				}
			}
		}
		if feed != nil {
			feed.record(line.refusal)
		}
		return false
	}
	w.mu.Unlock()
	return becameLive
}

func (w *refusalWatchT) giveUp(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = watchUnavailable
	w.degradeLocked()
	w.reason = "the kernel's sandbox reports could not be read"
	if err != nil {
		w.reason += ": " + err.Error()
	}
	for _, feed := range w.feeds {
		feed.degrade(WitnessUnavailable)
	}
	slog.Warn("sandbox refusal watch unavailable", "component", "sandbox", "reason", w.reason)
}

// degradeLocked cancels barriers and marks active witnesses incomplete.
func (w *refusalWatchT) degradeLocked() {
	for tag, probe := range w.probes {
		probe.cancel()
		delete(w.probes, tag)
	}
	for _, feed := range w.feeds {
		feed.degrade(WitnessIncomplete)
	}
}

// feedOfProcess attributes a descendant through its lineage. known without a
// feed is a descendant of an action that is over.
func (w *refusalWatchT) feedOfProcess(pid int) (feed *refusalFeed, known bool) {
	line, ok := lineage.Of(pid)
	if !ok {
		return nil, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lineages[string(line.ID())], true
}

// loseUnattributed takes an untagged report whose process no lineage names. A
// process older than this one belongs to another app. Any other, also one that
// is gone, may belong to any running action, so each of them lost a report.
func (w *refusalWatchT) loseUnattributed(pid int) {
	if started, ok := osprocess.StartTime(pid); ok {
		if own, ok := osprocess.StartTime(os.Getpid()); ok && started < own {
			return
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, feed := range w.feeds {
		feed.degrade(WitnessIncomplete)
	}
}

// bindLineage lets reports that lost their tag reach the action by process.
func (w *refusalWatchT) bindLineage(tag, lineageID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if feed := w.feeds[tag]; feed != nil && lineageID != "" {
		feed.lineage = lineageID
		w.lineages[lineageID] = feed
	}
}

// register opens the feed an action's tagged refusals reach.
func (w *refusalWatchT) register(tag string, rules FilesystemRules) *refusalFeed {
	feed := newRefusalFeed(rules)
	w.mu.Lock()
	defer w.mu.Unlock()
	switch w.state {
	case watchLive:
		if w.supervised {
			// Linux reports mediated refusals. Direct kernel denials, including
			// Landlock denials, have no refusal stream.
			feed.ledger.Witness = WitnessIncomplete
		}
	case watchStarting:
		feed.degrade(WitnessIncomplete)
	default:
		feed.degrade(WitnessUnavailable)
	}
	w.feeds[tag] = feed
	return feed
}

func (w *refusalWatchT) unregister(tag string) {
	w.mu.Lock()
	if feed := w.feeds[tag]; feed != nil && feed.lineage != "" {
		delete(w.lineages, feed.lineage)
	}
	delete(w.feeds, tag)
	w.mu.Unlock()
}

// settle waits for a kernel refusal barrier; silent stream loss remains possible.
// Supervised reports settle when every launch's report pipe has closed.
func (w *refusalWatchT) settle(ctx context.Context, feed *refusalFeed) {
	w.mu.Lock()
	if w.supervised {
		w.mu.Unlock()
		feed.awaitReports(ctx)
		return
	}
	if w.state != watchLive || feed.currentWitness() != WitnessKernel {
		w.mu.Unlock()
		return
	}
	// Final evidence survives request cancellation; stream loss cancels its probe.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalSettleTimeout)
	tag := newRefusalNonce()
	probe := &refusalProbe{arrived: make(chan struct{}), cancel: cancel}
	w.probes[tag] = probe
	source := w.source
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.probes, tag)
		w.mu.Unlock()
	}()
	if err := source.probe(ctx, tag); err != nil {
		feed.degrade(WitnessIncomplete)
		return
	}
	select {
	case <-probe.arrived:
	case <-ctx.Done():
		feed.degrade(WitnessIncomplete)
	}
}

func newRefusalNonce() string {
	b := make([]byte, refusalTagBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type refusalFeed struct {
	// reports counts launch report pipes still open.
	reports    sync.WaitGroup
	mu         sync.Mutex
	rules      FilesystemRules
	ownSockets map[string]string
	folders    projectFolders
	ledger     refusalLedger
	// lineage is the action's descendant lineage, once bound.
	lineage string
	// listening are the approved ports the action's processes began to listen
	// on, closed ones included. onListen runs at each report.
	listening []uint16
	onListen  func()
}

func newRefusalFeed(rules FilesystemRules) *refusalFeed {
	return &refusalFeed{rules: rules, folders: projectFoldersOf(rules), ledger: refusalLedger{SandboxRefusals: SandboxRefusals{Witness: WitnessKernel}}}
}

// record folds one report into the feed.
func (f *refusalFeed) record(k kernelRefusal) {
	if !k.Truncated && isHarmlessRefusal(k.Operation, k.Target) {
		return
	}
	createsDirectory := k.CreatesDirectory && k.Operation == fileWriteCreateOperation
	f.mu.Lock()
	defer f.mu.Unlock()
	if !k.Truncated && f.ledger.repeat(refusalIdentity{operation: k.Operation, target: k.Target, createsDirectory: createsDirectory}, k.Count) != nil {
		return
	}
	refusal := routeRefusal(f.rules, k.Operation, k.Target, k.Truncated)
	refusal.Process, refusal.Count = k.Process, k.Count
	refusal.CreatesDirectory = createsDirectory
	if refusal.Layer == "" && k.Operation == fileWriteCreateOperation && !k.Truncated {
		refusal.ProjectFolder = f.folders.answer(k.Target, createsDirectory)
	}
	if refusal.ReviewsDirectoryCreation() {
		refusal.Grant = refusal.Target
	}
	if refusal.Recovery == RecoverSocketPath && !k.Truncated && len(f.ownSockets) > 0 {
		ref, ok := f.ownSockets[k.Target]
		if !ok {
			if canonical := fspath.CanonicalPath(k.Target); canonical != "" {
				ref, ok = f.ownSockets[canonical]
			}
		}
		if ok {
			refusal.OwnSocketReferenceAvailable = true
			refusal.OwnSocketReference = ref
		}
	}
	f.ledger.add(refusal)
}

// listens records that a process of the action began to listen on port.
func (f *refusalFeed) listens(port uint16) {
	f.mu.Lock()
	if !slices.Contains(f.listening, port) {
		f.listening = append(f.listening, port)
	}
	changed := f.onListen
	f.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// onListening calls changed at each report of a listener, and at once if one came before.
func (f *refusalFeed) onListening(changed func()) {
	f.mu.Lock()
	f.onListen = changed
	before := len(f.listening) > 0
	f.mu.Unlock()
	if before {
		changed()
	}
}

func (f *refusalFeed) reportedListening(port uint16) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.listening, port)
}

// awaitReports waits, within the settle bound, for every launch's report pipe
// to close; a pipe still open then degrades the record.
func (f *refusalFeed) awaitReports(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		f.reports.Wait()
		close(done)
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalSettleTimeout)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		f.degrade(WitnessIncomplete)
	}
}

func (f *refusalFeed) snapshot() SandboxRefusals {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.ledger.SandboxRefusals
	out.Refusals, out.Omitted = slices.Clone(out.Refusals), slices.Clone(out.Omitted)
	return out
}

func (f *refusalFeed) currentWitness() RefusalWitness {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ledger.Witness
}

// degrade records lost reports and lowers the witness; it never restores
// completeness.
func (f *refusalFeed) degrade(to RefusalWitness) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledger.SandboxRefusals = f.ledger.Losing(to)
}

// harmlessRefusals maps an operation to the targets whose refusal a program ignores.
type harmlessRefusals map[string][]*regexp.Regexp

func (h harmlessRefusals) covers(operation, target string) bool {
	for _, pattern := range h[operation] {
		if pattern.MatchString(target) {
			return true
		}
	}
	return false
}

var bundledHarmlessRefusals = sync.OnceValues(func() (harmlessRefusals, error) {
	raw, err := config.Read(config.HarmlessRefusals)
	if err != nil {
		return nil, fmt.Errorf("harmless refusals: %w", err)
	}
	return parseHarmlessRefusals(raw)
})

// CheckHarmlessRefusals reports whether the bundled catalog can be used.
func CheckHarmlessRefusals() error {
	_, err := bundledHarmlessRefusals()
	return err
}

func isHarmlessRefusal(operation, target string) bool {
	catalog, err := bundledHarmlessRefusals()
	return err == nil && catalog.covers(operation, target)
}

func parseHarmlessRefusals(raw []byte) (harmlessRefusals, error) {
	var file struct {
		Version  int `yaml:"version"`
		Refusals []struct {
			Reason    string   `yaml:"reason"`
			Operation string   `yaml:"operation"`
			Targets   []string `yaml:"targets"`
		} `yaml:"refusals"`
	}
	if err := config.DecodeYAML(raw, &file); err != nil {
		return nil, fmt.Errorf("harmless refusals: %w", err)
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("harmless refusals: version %d is not supported", file.Version)
	}
	catalog := harmlessRefusals{}
	for _, entry := range file.Refusals {
		if strings.TrimSpace(entry.Reason) == "" || entry.Operation == "" || len(entry.Targets) == 0 {
			return nil, errors.New("harmless refusals: an entry needs a reason, an operation and targets")
		}
		for _, target := range entry.Targets {
			pattern, err := harmlessTarget(target)
			if err != nil {
				return nil, err
			}
			catalog[entry.Operation] = append(catalog[entry.Operation], pattern)
		}
	}
	return catalog, nil
}

func harmlessTarget(target string) (*regexp.Regexp, error) {
	rest, anywhere := strings.CutPrefix(target, "**/")
	if rest == "" || !anywhere && !strings.HasPrefix(rest, "/") || strings.Contains(rest, "**") {
		return nil, fmt.Errorf("harmless refusals: target %q is neither a full path nor a name in any folder", target)
	}
	quoted := strings.NewReplacer(`\*`, `[^/]+`, `<number>`, `[0-9]+`).Replace(regexp.QuoteMeta(rest))
	if anywhere {
		quoted = `(?:.*/)?` + quoted
	}
	return regexp.Compile(`(?s)\A` + quoted + `\z`)
}
