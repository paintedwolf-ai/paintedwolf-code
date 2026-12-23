package app

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/internal/workcount"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	watchQueryStepInterval = 250 * time.Millisecond
	watchQueryWakeBatch    = 512
)

var errWatchEventsClosed = errors.New("watch event subscription closed")

// watchQueryPump carries committed revisions and observed events to the query
// engine and steps its deadlines.
type watchQueryPump struct {
	engine    *queryengine.Engine
	store     *queryengine.SQLStore
	evaluator *appWatchQueryEvaluator
	hub       events.ReplayHub
	wake      chan struct{}
	sequence  int64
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
	ticker := time.NewTicker(watchQueryStepInterval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("app.watchQueryPump", watchQueryStepInterval)
	defer tick.Stop()
	if err := p.drainAndStep(ctx); err != nil {
		return err
	}
	for {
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
		case <-ticker.C:
			tick.Wake()
			p.step(ctx)
		}
	}
}

func (p *watchQueryPump) observe(stores []string) {
	p.sequence++
	for _, store := range stores {
		p.evaluator.NotifyObservedStore(store, p.sequence)
	}
}

// step runs only for a wake or a tick, since retry delays count steps.
func (p *watchQueryPump) step(ctx context.Context) {
	p.engine.StepDueDeadlines(ctx)
	p.engine.StepScheduler(ctx)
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
