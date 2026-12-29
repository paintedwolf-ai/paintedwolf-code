package briefing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

// Engine resolves targets against stored results and generates only missing
// sections, sharing in-flight work by manifest hash across targets.
type Engine struct {
	store     Store
	generator Generator
	publisher Publisher
	scheduler *Scheduler
	logger    *slog.Logger
	flights   flightGroup
	admitMu   sync.Mutex
	admit     map[string]*targetLock
}

type targetLock struct {
	mu   sync.Mutex
	refs int
}

func (e *Engine) lockTarget(key string) func() {
	e.admitMu.Lock()
	if e.admit == nil {
		e.admit = map[string]*targetLock{}
	}
	tl := e.admit[key]
	if tl == nil {
		tl = &targetLock{}
		e.admit[key] = tl
	}
	tl.refs++
	e.admitMu.Unlock()
	tl.mu.Lock()
	return func() {
		tl.mu.Unlock()
		e.admitMu.Lock()
		tl.refs--
		if tl.refs == 0 {
			delete(e.admit, key)
		}
		e.admitMu.Unlock()
	}
}

func NewEngine(scheduler *Scheduler, store Store, generator Generator, publisher Publisher, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{store: store, generator: generator, publisher: publisher, scheduler: scheduler, logger: logger}
}

type resolved struct {
	request Request
	epoch   int64
	hashes  []SectionHash
	results map[string]Result
	missing []int
}

func (e *Engine) resolve(ctx context.Context, request Request) (resolved, error) {
	out := resolved{request: request, results: map[string]Result{}}
	epoch, err := e.store.Epoch(ctx, request.ProjectID)
	if err != nil {
		return out, err
	}
	out.epoch = epoch
	var lookup []string
	for i, section := range request.Sections {
		if section.ID != section.Manifest.SectionID {
			return out, fmt.Errorf("briefing section %q carries manifest for %q", section.ID, section.Manifest.SectionID)
		}
		hash, err := section.Manifest.Hash()
		if err != nil {
			return out, err
		}
		out.hashes = append(out.hashes, SectionHash{SectionID: section.ID, ManifestHash: hash})
		switch section.Mode {
		case Deterministic:
			out.results[hash] = Result{Text: section.Text, Source: SourceDeterministic}
		case Generated:
			if section.Prompt.User == "" {
				return out, fmt.Errorf("briefing section %q has no prompt", section.ID)
			}
			lookup = append(lookup, hash)
			// Without a model only a fallback can fill the section, so no
			// attempt waits on text that cannot arrive.
			if e.generator != nil || section.Fallback != "" {
				out.missing = append(out.missing, i)
			}
		default:
			lookup = append(lookup, hash)
		}
	}
	stored, err := e.store.GetResults(ctx, request.ProjectID, lookup)
	if err != nil {
		return out, err
	}
	for hash, result := range stored {
		out.results[hash] = result
	}
	missing := out.missing[:0]
	for _, i := range out.missing {
		if result, ok := out.results[out.hashes[i].ManifestHash]; !ok || result.Source == SourceFallback {
			missing = append(missing, i)
		}
	}
	out.missing = missing
	return out, nil
}

// present lists the sections that have text, which is what a record holds.
func (r resolved) present() []SectionHash {
	var out []SectionHash
	for _, hash := range r.hashes {
		if _, ok := r.results[hash.ManifestHash]; ok {
			out = append(out, hash)
		}
	}
	return out
}

func (r resolved) snapshot(status Status, attempt, recordID string, revision int64, before map[string]Result) Snapshot {
	snap := Snapshot{ProfileID: r.request.ProfileID, TargetKey: r.request.TargetKey, Status: status, AttemptID: attempt, RecordID: recordID, Epoch: r.epoch, Revision: revision}
	for _, hash := range r.hashes {
		state := SectionState{ID: hash.SectionID, ManifestHash: hash.ManifestHash}
		if result, ok := r.results[hash.ManifestHash]; ok {
			result := result
			state.Result = &result
			prior, existed := before[hash.ManifestHash]
			state.Reused = existed && result.Source != SourceDeterministic && prior.Source == result.Source && prior.Text == result.Text
		}
		snap.Sections = append(snap.Sections, state)
	}
	return snap
}

// Request returns a complete snapshot when every section is stored, lookup
// or deterministic, and otherwise admits or joins one attempt.
func (e *Engine) Request(ctx context.Context, request Request) (Snapshot, error) {
	r, err := e.resolve(ctx, request)
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := e.request(ctx, r)
	e.logRequest(ctx, r, snap, err)
	return snap, err
}

// logRequest records why a request produced what it did: each section's mode
// and whether its text was already stored.
func (e *Engine) logRequest(ctx context.Context, r resolved, snap Snapshot, err error) {
	sections := make([]string, 0, len(r.request.Sections))
	for i, section := range r.request.Sections {
		state := "missing"
		if _, ok := r.results[r.hashes[i].ManifestHash]; ok {
			state = "stored"
		}
		sections = append(sections, section.ID+":"+section.Mode.String()+":"+state)
	}
	e.logger.InfoContext(ctx, "briefing request", "profile", r.request.ProfileID, "target", r.request.TargetKey,
		"trigger", r.request.Trigger(), "status", string(snap.Status), "error_code", snap.ErrorCode,
		"sections", strings.Join(sections, ","), "failed", err != nil)
}

func (e *Engine) request(ctx context.Context, r resolved) (Snapshot, error) {
	request := r.request
	stored := maps.Clone(r.results)
	if len(r.missing) == 0 {
		snap, err := e.settle(ctx, r, "", stored)
		if request.Manual {
			snap.Regenerate = InputsUnchanged
		}
		return snap, err
	}
	unlock := e.lockTarget(request.ProjectID + "\x00" + request.ProfileID + "\x00" + request.TargetKey)
	started, err := e.store.StartAttempt(ctx, request, r.epoch, r.hashes)
	if err != nil {
		unlock()
		return Snapshot{}, err
	}
	attempt := started.ID
	if started.Cooling != nil {
		unlock()
		snap := r.snapshot(StatusFailed, attempt, "", started.Revision, stored)
		snap.ErrorCode, snap.Error = started.Cooling.Code, started.Cooling.Message
		snap.SectionFailures = started.Cooling.Sections
		return snap, nil
	}
	snap := r.snapshot(StatusPending, attempt, "", started.Revision, stored)
	if request.Manual {
		snap.Regenerate = Started
	}
	if started.Joined && !e.scheduler.Has(jobKey(request, attempt)) {
		// No run holds the attempt, so it can never settle: end it and start anew.
		e.fail(ctx, r, attempt, Failure{Code: CodeInterrupted})
		unlock()
		again, err := e.resolve(ctx, request)
		if err != nil {
			return Snapshot{}, err
		}
		return e.request(ctx, again)
	}
	if started.Joined {
		// A manual request promotes queued work it joins.
		if request.Manual {
			e.scheduler.Promote(jobKey(request, attempt))
		}
		unlock()
		return snap, nil
	}
	// The job fills in results while the caller still reads its own resolution.
	run := r
	run.results = maps.Clone(r.results)
	job := Job{
		Key: jobKey(request, attempt), Project: request.ProjectID,
		Manual: request.Manual, Policy: request.Policy,
		Run: func(ctx context.Context) { e.generate(ctx, run, attempt, stored) },
		Expired: func(ctx context.Context) {
			failure := attemptStageFailure(run, CodeQueueExpired, api.BriefingFailureStageQueue, api.BriefingFailureKindQueueExpired, ErrQueueExpired.Error())
			e.fail(ctx, run, attempt, failure)
		},
	}
	if _, err := e.scheduler.Submit(ctx, job); err != nil {
		failure := attemptStageFailure(r, CodeAdmissionRefused, api.BriefingFailureStageAdmission, api.BriefingFailureKindSlotBusy, "admission failed")
		e.fail(context.WithoutCancel(ctx), r, attempt, failure)
		unlock()
		return Snapshot{}, err
	}
	unlock()
	return snap, nil
}

func (e *Engine) settle(ctx context.Context, r resolved, attempt string, stored map[string]Result) (Snapshot, error) {
	for _, hash := range r.hashes {
		result, ok := r.results[hash.ManifestHash]
		if !ok || result.Source != SourceDeterministic {
			continue
		}
		// Deterministic text is a function of its manifest, so storing it again is a no-op.
		if err := e.store.PutResult(ctx, r.request.ProjectID, r.epoch, r.manifest(hash.SectionID), hash.ManifestHash, result); err != nil {
			return Snapshot{}, err
		}
	}
	sections := r.present()
	recordID := RecordID(r.request.ProfileID, r.request.Version, sections)
	record := Record{ID: recordID, ProfileID: r.request.ProfileID, Version: r.request.Version, Sections: sections, Origin: RecordOrigin{AttemptID: attempt, Trigger: r.request.Trigger()}}
	if err := e.store.PutRecord(ctx, r.request.ProjectID, r.epoch, record); err != nil {
		return Snapshot{}, err
	}
	var settled Settled
	var err error
	if attempt != "" {
		settled, err = e.store.CompleteAttempt(ctx, r.request, attempt, r.hashes, recordID)
	} else {
		settled, err = e.store.Resolve(ctx, r.request, r.epoch, r.hashes, recordID)
	}
	if err != nil || !settled.Applied {
		return Snapshot{}, errors.Join(err, errSuperseded)
	}
	snap := r.snapshot(StatusComplete, attempt, recordID, settled.Revision, stored)
	if e.publisher != nil && attempt != "" {
		e.publisher.PublishSnapshot(ctx, r.request.ProjectID, snap)
	}
	return snap, nil
}

var errSuperseded = errors.New("briefing attempt was superseded")

// engineJobPrefix marks the engine's jobs on a scheduler shared with others.
const engineJobPrefix = "briefing\x00"

// jobKey scopes each scheduler entry to its specific attempt so a follow-up
// request admitted right after CompleteAttempt/PublishSnapshot cannot falsely
// join the previous run before Scheduler.finish removes it.
func jobKey(request Request, attempt string) string {
	return engineJobPrefix + request.ProjectID + "\x00" + request.ProfileID + "\x00" + request.TargetKey + "\x00" + attempt
}

// JobProfile names the profile an engine job serves, or empty for any other job.
func JobProfile(job Job) string {
	rest, ok := strings.CutPrefix(job.Key, engineJobPrefix)
	if !ok {
		return ""
	}
	if parts := strings.SplitN(rest, "\x00", 3); len(parts) == 3 {
		return parts[1]
	}
	return ""
}

func (r resolved) manifest(sectionID string) Manifest {
	for _, section := range r.request.Sections {
		if section.ID == sectionID {
			return section.Manifest
		}
	}
	return Manifest{}
}
