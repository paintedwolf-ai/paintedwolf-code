package watchqueries

import (
	"context"
	"encoding/json"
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

// Queries runs the watched queries of all sessions: it carries committed
// revisions and observed events to the query engine and steps it when a
// deadline or a retry is due.
type Queries struct {
	engine     *queryengine.Engine
	store      *queryengine.SQLStore
	evaluator  *evaluator
	arbiter    *queryengine.SQLDeliveryArbiter
	recipients *Recipients
	hub        events.ReplayHub
	wake       chan struct{}
	sequence   int64
	running    sync.WaitGroup
	projects   func(context.Context) ([]project.Project, error)
	follow     func(ctx context.Context, projectID string) (release func())
	followed   map[string]func()
	drafts     map[string]draftState

	mu      sync.Mutex
	commits []workspace.Commit
	noticed []observedStore
}

// Committed notes a commit to a managed database. It never waits, because the
// writer is still running.
func (p *Queries) Committed(commit workspace.Commit) {
	p.mu.Lock()
	if !slices.Contains(p.commits, commit) {
		p.commits = append(p.commits, commit)
	}
	p.mu.Unlock()
	p.Wake()
}

// Noticed notes a change to a store in memory or to followed files. It never waits, because every
// notice passes through its caller.
func (p *Queries) Noticed(parts []observedStore) {
	p.mu.Lock()
	for _, part := range parts {
		if !slices.Contains(p.noticed, part) {
			p.noticed = append(p.noticed, part)
		}
	}
	p.mu.Unlock()
	p.Wake()
}

func (p *Queries) signalNoted() {
	p.mu.Lock()
	commits, noticed := p.commits, p.noticed
	p.commits, p.noticed = nil, nil
	p.mu.Unlock()
	for _, part := range noticed {
		if part.rearms {
			p.engine.SignalAdvance(queryengine.AdvanceEvent{
				Kind: queryengine.AdvanceObserved, Store: queryengine.StoreKey{Root: part.root, Store: part.store},
				ProjectID: part.project, SessionID: part.session, Rearms: true,
			})
			continue
		}
		p.observe([]string{part.store}, []observedStore{part})
	}
	for _, commit := range commits {
		p.engine.SignalAdvance(queryengine.AdvanceEvent{
			Kind: queryengine.AdvanceData, ProjectID: commit.Project,
			Store: queryengine.StoreKey{Database: commit.Database, Store: sqlshape.UserDataStore},
		})
	}
}

// Wake makes the runner look for work.
func (q *Queries) Wake() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Run steps the engine until ctx ends. A lost event subscription ends the run;
// the next one counts every observed store as changed, since events were missed.
func (q *Queries) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	q.followed, q.drafts = map[string]func(){}, map[string]draftState{}
	defer q.releaseProjects()
	defer q.evaluator.followed.release(func(string) bool { return false })
	if q.evaluator.probes != nil {
		defer q.evaluator.probes.Release(func(string) bool { return false })
	}
	defer q.running.Wait()
	defer stop()
	var observed <-chan wire.EventEnvelope
	if q.hub != nil {
		ch, unsubscribe, err := q.hub.Subscribe(ctx, events.Subscription{
			Viewer: people.Person{ID: "watch-query-engine", Role: wire.PersonRoleOwner},
		})
		if err != nil {
			return err
		}
		defer unsubscribe()
		observed = ch
		q.observe(observedStores(), []observedStore{{}})
	}
	q.engine.ReconsiderVisibility(ctx)
	if err := q.drainAndStep(ctx); err != nil {
		return err
	}
	timer := time.NewTimer(watchQueryLongestWait)
	defer timer.Stop()
	for {
		q.followProjects(ctx)
		q.evaluator.followed.release(q.engine.Live)
		if q.evaluator.probes != nil {
			q.evaluator.probes.Release(q.engine.Live)
		}
		var due <-chan time.Time
		if at, ok := q.engine.NextStep(); ok {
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
			q.forgetDeleted(event)
			if stores := observedStoresForEvent(event); len(stores) > 0 && (event.Topic != wire.EventTopicEditorDocument || q.changesDraft(event)) {
				q.observe(stores, q.scopes(ctx, event))
			}
			if eventTopicChangesVisibility(event.Topic) {
				q.engine.ReconsiderVisibility(ctx)
			}
		case <-q.wake:
			if err := q.drainAndStep(ctx); err != nil {
				return err
			}
		case <-due:
			q.step(ctx)
		}
	}
}

func (p *Queries) observe(stores []string, scopes []observedStore) {
	p.sequence++
	for _, store := range stores {
		for _, part := range scopes {
			part.store = store
			p.evaluator.ObservedStoreAdvanced(part, p.sequence)
		}
	}
}

// forgetDeleted drops what the engine holds for a deleted session. A missed
// event leaves subscriptions that the store ends at their next write.
func (q *Queries) forgetDeleted(event wire.EventEnvelope) {
	if event.Topic != wire.EventTopicSession {
		return
	}
	var session wire.SessionEvent
	if json.Unmarshal(event.Data, &session) != nil || session.Action != wire.SessionEventActionDeleted {
		return
	}
	q.engine.ForgetSession(session.ID)
	q.arbiter.ForgetSession(session.ID)
}

func (q *Queries) step(ctx context.Context) {
	q.engine.StepDueDeadlines(ctx)
	q.engine.StartEvaluations(ctx, &q.running)
}

func (q *Queries) drainAndStep(ctx context.Context) error {
	q.signalNoted()
	for {
		rows, err := q.store.DrainWakeWork(ctx, watchQueryWakeBatch)
		if err != nil {
			return err
		}
		for _, row := range q.byProject(ctx, rows) {
			q.engine.SignalHostAdvance(row)
		}
		if len(rows) < watchQueryWakeBatch {
			q.step(ctx)
			return nil
		}
	}
}
