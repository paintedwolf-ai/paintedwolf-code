package app

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	watchQueryWakeBatch = 512
	// A timer stands still while the machine sleeps, so a long wait for a
	// deadline is measured again this often.
	watchQueryLongestWait = time.Minute
)

var errWatchEventsClosed = errors.New("watch event subscription closed")

// watchQueryPump carries committed revisions and observed events to the query
// engine and steps it when a deadline or a retry is due.
type watchQueryPump struct {
	engine    *queryengine.Engine
	store     *queryengine.SQLStore
	evaluator *appWatchQueryEvaluator
	hub       events.ReplayHub
	wake      chan struct{}
	sequence  int64

	mu      sync.Mutex
	commits []workspace.Commit
}

// Committed notes a commit to a managed database. It never waits, because the
// writer is still running.
func (p *watchQueryPump) Committed(commit workspace.Commit) {
	p.mu.Lock()
	if !slices.Contains(p.commits, commit) {
		p.commits = append(p.commits, commit)
	}
	p.mu.Unlock()
	p.signal()
}

func (p *watchQueryPump) signalCommits() {
	p.mu.Lock()
	commits := p.commits
	p.commits = nil
	p.mu.Unlock()
	for _, commit := range commits {
		p.engine.SignalAdvance(queryengine.AdvanceEvent{
			Kind: queryengine.AdvanceData, SessionID: commit.Session,
			Store: queryengine.StoreKey{Database: commit.Database, Store: sqlshape.UserDataStore},
		})
	}
}

func (p *watchQueryPump) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run steps the engine until ctx ends. A lost event subscription ends the run;
// the next one counts every observed store as changed, since events were missed.
func (p *watchQueryPump) Run(ctx context.Context) error {
	var observed <-chan wire.EventEnvelope
	if p.hub != nil {
		ch, unsubscribe, err := p.hub.Subscribe(ctx, events.Subscription{
			Viewer: people.Person{ID: "watch-query-engine", Role: wire.PersonRoleOwner},
		})
		if err != nil {
			return err
		}
		defer unsubscribe()
		observed = ch
		p.observe(observedStores())
	}
	if err := p.drainAndStep(ctx); err != nil {
		return err
	}
	timer := time.NewTimer(watchQueryLongestWait)
	defer timer.Stop()
	for {
		var due <-chan time.Time
		if at, ok := p.engine.NextStep(); ok {
			timer.Reset(min(time.Until(at), watchQueryLongestWait))
			due = timer.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-observed:
			if !ok {
				return errWatchEventsClosed
			}
			p.observe(observedStoresForEvent(event.Topic))
		case <-p.wake:
			if err := p.drainAndStep(ctx); err != nil {
				return err
			}
		case <-due:
			p.step(ctx)
		}
	}
}

func (p *watchQueryPump) observe(stores []string) {
	p.sequence++
	for _, store := range stores {
		p.evaluator.ObservedStoreAdvanced(store, "", p.sequence)
	}
}

func (p *watchQueryPump) step(ctx context.Context) {
	p.engine.StepDueDeadlines(ctx)
	p.engine.StepScheduler(ctx)
}

func (p *watchQueryPump) drainAndStep(ctx context.Context) error {
	p.signalCommits()
	for {
		rows, err := p.store.DrainWakeWork(ctx, watchQueryWakeBatch)
		if err != nil {
			return err
		}
		for _, row := range rows {
			p.engine.SignalHostAdvance(row)
		}
		if len(rows) < watchQueryWakeBatch {
			p.step(ctx)
			return nil
		}
	}
}
