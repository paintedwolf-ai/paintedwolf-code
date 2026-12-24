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
	"github.com/lycaon/lycaon/internal/project"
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
	projects  func(context.Context) ([]project.Project, error)
	follow    func(ctx context.Context, projectID string) (release func())
	followed  map[string]func()
	drafts    map[string]draftState

	mu      sync.Mutex
	commits []workspace.Commit
	noticed []observedStore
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

// Noticed notes a change to followed files. It never waits, because every
// notice passes through its caller.
func (p *watchQueryPump) Noticed(parts []observedStore) {
	p.mu.Lock()
	for _, part := range parts {
		if !slices.Contains(p.noticed, part) {
			p.noticed = append(p.noticed, part)
		}
	}
	p.mu.Unlock()
	p.signal()
}

func (p *watchQueryPump) signalNoted() {
	p.mu.Lock()
	commits, noticed := p.commits, p.noticed
	p.commits, p.noticed = nil, nil
	p.mu.Unlock()
	for _, part := range noticed {
		p.observe([]string{part.store}, []observedStore{part})
	}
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
	p.followed, p.drafts = map[string]func(){}, map[string]draftState{}
	defer p.releaseProjects()
	defer p.evaluator.followed.release(func(string) bool { return false })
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
		p.observe(observedStores(), []observedStore{{}})
	}
	if err := p.drainAndStep(ctx); err != nil {
		return err
	}
	timer := time.NewTimer(watchQueryLongestWait)
	defer timer.Stop()
	for {
		p.followProjects(ctx)
		p.evaluator.followed.release(p.engine.Live)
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
			if stores := observedStoresForEvent(event.Topic); len(stores) > 0 && (event.Topic != wire.EventTopicEditorDocument || p.changesDraft(event)) {
				p.observe(stores, p.scopes(ctx, event))
			}
		case <-p.wake:
			if err := p.drainAndStep(ctx); err != nil {
				return err
			}
		case <-due:
			p.step(ctx)
		}
	}
}

func (p *watchQueryPump) observe(stores []string, scopes []observedStore) {
	p.sequence++
	for _, store := range stores {
		for _, part := range scopes {
			part.store = store
			p.evaluator.ObservedStoreAdvanced(part, p.sequence)
		}
	}
}

func (p *watchQueryPump) step(ctx context.Context) {
	p.engine.StepDueDeadlines(ctx)
	p.engine.StepScheduler(ctx)
}

func (p *watchQueryPump) drainAndStep(ctx context.Context) error {
	p.signalNoted()
	for {
		rows, err := p.store.DrainWakeWork(ctx, watchQueryWakeBatch)
		if err != nil {
			return err
		}
		for _, row := range p.byProject(ctx, rows) {
			p.engine.SignalHostAdvance(row)
		}
		if len(rows) < watchQueryWakeBatch {
			p.step(ctx)
			return nil
		}
	}
}
