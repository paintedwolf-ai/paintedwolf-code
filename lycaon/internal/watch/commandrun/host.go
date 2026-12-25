package commandrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/pathreads"
)

const (
	// runsPerProject is how many commands of one project run at once.
	runsPerProject = 2
	// stepInterval paces the scheduler while a stale run waits for its retry.
	// Without such a run nothing happens until something changes.
	stepInterval = 250 * time.Millisecond
)

// Target is one command as a recipient named it. A run acts with that
// recipient's authority, so another recipient's same command is another target.
type Target struct {
	ProjectID   string `json:"project_id"`
	SessionID   string `json:"session_id"`
	OwnerID     string `json:"owner_id"`
	Role        string `json:"role,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	Command     string `json:"command"`
}

// Key identifies the runner of a target.
func (t Target) Key() string {
	encoded, err := json.Marshal(t)
	if err != nil {
		panic(fmt.Errorf("encode command target: %w", err))
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Ran is what one run left.
type Ran struct {
	Outcome Outcome
	Result  *Result
}

// Config connects a Host to what runs, stores and follows.
type Config struct {
	// Run runs a command once. ctx reports every read and ends the run.
	Run func(ctx context.Context, target Target, key string) Ran
	// Follow makes a later change to paths call Host.Followed. It is called
	// with the paths of the newest run and replaces the ones before.
	Follow func(key string, target Target, paths []string) error
	// Unfollow ends Follow for a runner that is gone.
	Unfollow func(key string)
	// Advanced tells that rows of a session's command results changed.
	Advanced func(target Target)
	Store    Store
	Now      func() time.Time
}

// Stored is a runner as it is kept across restarts.
type Stored struct {
	Key    string               `json:"-"`
	Target Target               `json:"target"`
	Runner Runner               `json:"runner"`
	Ended  map[string]EndReason `json:"ended,omitempty"`
}

// Store keeps runners.
type Store interface {
	Load(ctx context.Context) ([]Stored, error)
	Save(ctx context.Context, runner Stored) error
	Delete(ctx context.Context, key string) error
}

// Host runs watched commands again when what they read changes.
type Host struct {
	cfg  Config
	wake chan struct{}

	mu      sync.Mutex
	entries map[string]*entry
	bySub   map[string]*entry
	running map[string]int
	// dropped are the keys whose stored runner goes with the next save.
	dropped map[string]struct{}
	work    sync.WaitGroup
}

type entry struct {
	target Target
	runner Runner
	// ended holds subscriptions that end once they saw their last row.
	ended map[string]EndReason
	// reads is what the newest finished run read, and what the runs cut off
	// since then read.
	reads      []*pathreads.Set
	repository bool
	cancel     context.CancelFunc
	// revision counts changes, saved the ones that are stored.
	revision, saved int64
	gone            bool
}

// NewHost returns a host without runners.
func NewHost(cfg Config) *Host {
	return &Host{cfg: cfg, wake: make(chan struct{}, 1), entries: map[string]*entry{}, bySub: map[string]*entry{}, running: map[string]int{}, dropped: map[string]struct{}{}}
}

// Restore loads the stored runners. Each runs once, because nothing tells
// whether its inputs changed while the host was not there.
func (h *Host) Restore(ctx context.Context) error {
	stored, err := h.cfg.Store.Load(ctx)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range stored {
		e := &entry{target: s.Target, runner: s.Runner, ended: s.Ended}
		if e.ended == nil {
			e.ended = map[string]EndReason{}
		}
		maps.Copy(e.ended, e.runner.Restore(h.cfg.Now()))
		e.runner.Changed()
		e.revision++
		h.entries[s.Key] = e
		for id := range e.runner.Subscribers {
			h.bySub[id] = e
		}
	}
	h.signal()
	return nil
}

// View is what one evaluation of a subscription sees.
type View struct {
	// Row is nil until a run answers the subscription.
	Row *Row
	// Ends is set once the subscription has seen its last row.
	Ends EndReason
}

// Row is one row of command results.
type Row struct {
	Key     string
	Command string
	Runs    int64
	Last    *Observation
	// Baseline supplies the exit status and the digests.
	Baseline *Observation
}

// Subscribe makes a subscription cause runs of target and returns what it sees
// now. A second call for the same subscription only looks.
func (h *Host) Subscribe(id string, target Target, allowance int) View {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.bySub[id]
	if e == nil {
		key := target.Key()
		if e = h.entries[key]; e == nil {
			e = &entry{target: target, ended: map[string]EndReason{}}
			h.entries[key] = e
		}
		e.runner.Subscribe(id, allowance)
		e.revision++
		h.bySub[id] = e
		h.signal()
	}
	answer := e.runner.Answers(id)
	if reason, ended := e.ended[id]; ended && (answer == nil || e.runner.Subscribers[id].Seen >= answer.Run) {
		return View{Ends: reason}
	}
	if answer == nil {
		return View{}
	}
	return View{Row: e.row(answer)}
}

// Seen tells that a subscription was evaluated against the view it got.
func (h *Host) Seen(id string, view View) {
	if view.Row == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.bySub[id]
	if e == nil || e.runner.Subscribers[id].Seen >= view.Row.Baseline.Run {
		return
	}
	subscriber := e.runner.Subscribers[id]
	subscriber.Seen = view.Row.Baseline.Run
	e.runner.Subscribers[id] = subscriber
	e.revision++
	h.signal()
	if _, ended := e.ended[id]; ended {
		h.advanced(e)
	}
}

// Observed returns the row of a target that its recipient subscribes to, or
// nil. It never causes a run.
func (h *Host) Observed(target Target) *Row {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.entries[target.Key()]; e != nil && len(e.runner.Subscribers) > 0 {
		return e.row(e.runner.Baseline)
	}
	return nil
}

func (e *entry) row(baseline *Observation) *Row {
	return &Row{Key: e.target.Key(), Command: e.target.Command, Runs: e.runner.Runs, Last: e.runner.Last, Baseline: baseline}
}

// Release drops every subscription that live refuses, and stops a run that
// nobody waits for any more.
func (h *Host) Release(live func(id string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, e := range h.bySub {
		if live(id) {
			continue
		}
		delete(h.bySub, id)
		delete(e.ended, id)
		e.revision++
		h.signal()
		if e.runner.Unsubscribe(id) {
			e.gone = true
			if e.cancel != nil {
				e.cancel()
			}
			delete(h.entries, e.target.Key())
			h.cfg.Unfollow(e.target.Key())
			h.dropped[e.target.Key()] = struct{}{}
		}
	}
}

// Change is something that changed in a project.
type Change struct {
	ProjectID string
	// Written had new content or metadata; Replaced was created, deleted or
	// renamed.
	Written, Replaced []string
	// Repository is a change of the repository's state.
	Repository bool
	// Unknown is a change that names no complete set of paths.
	Unknown bool
}

// Changed asks for a run of every command that depends on the change.
func (h *Host) Changed(change Change) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.entries {
		if change.reaches(e) {
			h.changed(e)
		}
	}
}

func (c Change) reaches(e *entry) bool {
	if c.ProjectID != "" && c.ProjectID != e.target.ProjectID {
		return false
	}
	if c.Unknown || e.repository && (c.Repository || len(c.Written)+len(c.Replaced) > 0) {
		return true
	}
	return slices.ContainsFunc(e.reads, func(reads *pathreads.Set) bool {
		return slices.ContainsFunc(c.Written, reads.Written) || slices.ContainsFunc(c.Replaced, reads.Replaced)
	})
}

// Followed asks for a run after a notice from Follow.
func (h *Host) Followed(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.entries[key]; e != nil {
		h.changed(e)
	}
}

func (h *Host) changed(e *entry) {
	e.runner.Changed()
	e.revision++
	h.signal()
}

func (h *Host) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// advanced must not block and must not call the host, since mu is held.
func (h *Host) advanced(e *entry) { h.cfg.Advanced(e.target) }

// Run starts what is due until ctx ends, and then ends every run.
func (h *Host) Run(ctx context.Context) error {
	defer h.work.Wait()
	timer := time.NewTimer(stepInterval)
	defer timer.Stop()
	for {
		waiting := h.step(ctx)
		if err := h.save(ctx); err != nil {
			waiting = true
		}
		var due <-chan time.Time
		if waiting {
			timer.Reset(stepInterval)
			due = timer.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.wake:
		case <-due:
		}
	}
}

// step starts the runs that are due and reports whether one waits for a later
// step.
func (h *Host) step(ctx context.Context) (waiting bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(h.entries)) {
		e := h.entries[key]
		if h.running[e.target.ProjectID] == runsPerProject || len(e.ended) == len(e.runner.Subscribers) {
			continue
		}
		if !e.runner.Step() {
			waiting = waiting || e.runner.Active == nil && e.runner.StepsLeft > 0
			continue
		}
		e.revision++
		h.running[e.target.ProjectID]++
		runCtx, cancel := context.WithCancel(ctx)
		e.cancel = cancel
		h.work.Add(1)
		go func() {
			defer h.work.Done()
			defer cancel()
			h.run(runCtx, key, e)
		}()
	}
	return waiting
}

func (h *Host) run(ctx context.Context, key string, e *entry) {
	reads := &pathreads.Set{}
	ran := h.cfg.Run(pathreads.WithObserver(ctx, reads.Add), e.target, key)
	all := []*pathreads.Set{reads}
	if ran.Outcome.cutOff() {
		h.mu.Lock()
		all = append(all, e.reads...)
		h.mu.Unlock()
	}
	var followed error
	if ctx.Err() == nil {
		followed = h.cfg.Follow(key, e.target, pathsOf(all))
	}
	// The paths are followed from here on, so a change is either seen now or
	// told later.
	overtaken := reads.Overtaken()

	h.mu.Lock()
	defer h.mu.Unlock()
	h.running[e.target.ProjectID]--
	h.signal()
	e.cancel = nil
	if e.gone {
		h.cfg.Unfollow(key)
		return
	}
	e.reads = all
	e.repository = slices.ContainsFunc(all, (*pathreads.Set).Repository)
	if overtaken {
		e.runner.Changed()
	}
	ended := e.runner.Finish(ran.Outcome, ran.Result, h.cfg.Now())
	if !reads.Complete() {
		ended = e.runner.endAll(EndUnfollowed)
	} else if followed != nil {
		ended = e.runner.endAll(EndTooManyInputs)
	}
	for id, reason := range ended {
		if _, known := e.ended[id]; !known {
			e.ended[id] = reason
		}
	}
	e.revision++
	h.advanced(e)
}

func pathsOf(reads []*pathreads.Set) []string {
	var paths []string
	for _, set := range reads {
		paths = append(paths, set.Paths()...)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// save stores every runner that changed since it was stored.
func (h *Host) save(ctx context.Context) error {
	type change struct {
		e        *entry
		revision int64
		stored   Stored
	}
	h.mu.Lock()
	dropped := slices.Collect(maps.Keys(h.dropped))
	var changes []change
	for key, e := range h.entries {
		if e.revision != e.saved {
			changes = append(changes, change{e, e.revision, Stored{Key: key, Target: e.target, Runner: e.runner.clone(), Ended: maps.Clone(e.ended)}})
		}
	}
	h.mu.Unlock()
	for _, key := range dropped {
		if err := h.cfg.Store.Delete(ctx, key); err != nil {
			return err
		}
		h.mu.Lock()
		delete(h.dropped, key)
		h.mu.Unlock()
	}
	for _, c := range changes {
		if err := h.cfg.Store.Save(ctx, c.stored); err != nil {
			return err
		}
		h.mu.Lock()
		c.e.saved = c.revision
		h.mu.Unlock()
	}
	return nil
}
