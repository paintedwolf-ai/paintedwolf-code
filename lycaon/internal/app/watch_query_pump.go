package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	watchQueryWakeBatch = 512
	// A timer stands still while the machine sleeps, so a long wait for a
	// deadline is measured again this often.
	watchQueryLongestWait = time.Minute
)

// visibilityTopics report changes of what a session's reader may see: its own
// record, the roots of its project and the grants in the settings.
var visibilityTopics = []wire.EventTopic{wire.EventTopicSession, wire.EventTopicProject, wire.EventTopicSettings}

var errWatchEventsClosed = errors.New("watch event subscription closed")

// watchQueryPump carries committed revisions and observed events to the query
// engine and steps it when a deadline or a retry is due.
type watchQueryPump struct {
	engine    *queryengine.Engine
	store     *queryengine.SQLStore
	evaluator *appWatchQueryEvaluator
	arbiter   *queryengine.SQLDeliveryArbiter
	hub       events.ReplayHub
	wake      chan struct{}
	sequence  int64
	running   sync.WaitGroup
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
	ctx, stop := context.WithCancel(ctx)
	defer p.running.Wait()
	defer stop()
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
	p.engine.ReconsiderVisibility(ctx)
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
			p.forgetDeleted(event)
			p.observe(observedStoresForEvent(event.Topic))
			if slices.Contains(visibilityTopics, event.Topic) {
				p.engine.ReconsiderVisibility(ctx)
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

func (p *watchQueryPump) observe(stores []string) {
	p.sequence++
	for _, store := range stores {
		p.evaluator.ObservedStoreAdvanced(store, "", p.sequence)
	}
}

// forgetDeleted drops what the engine holds for a deleted session. A missed
// event leaves subscriptions that the store ends at their next write.
func (p *watchQueryPump) forgetDeleted(event wire.EventEnvelope) {
	if event.Topic != wire.EventTopicSession {
		return
	}
	var session wire.SessionEvent
	if json.Unmarshal(event.Data, &session) != nil || session.Action != wire.SessionEventActionDeleted {
		return
	}
	p.engine.ForgetSession(session.ID)
	p.arbiter.ForgetSession(session.ID)
}

func (p *watchQueryPump) step(ctx context.Context) {
	p.engine.StepDueDeadlines(ctx)
	p.engine.StartEvaluations(ctx, &p.running)
}

func (p *watchQueryPump) drainAndStep(ctx context.Context) error {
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
