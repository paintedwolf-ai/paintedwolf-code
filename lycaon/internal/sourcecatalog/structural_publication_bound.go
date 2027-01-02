package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/lycaon/lycaon/internal/pagedview"
)

var errStructuralHeadCompactionNeeded = errors.New("structural head compaction required")

// sharedCompaction serializes whole-tree compaction per store across both
// foreground publications over maxPublishedSegments and background checkpoints.
// Its mutex is a leaf lock and never held across store-mutex or I/O calls.
type sharedCompaction struct {
	mu            sync.Mutex
	active        *compactionFlight
	lastCompacted int64
	drained       bool
}

type compactionFlightKind uint8

const (
	compactionCandidate compactionFlightKind = iota
	compactionHead
	compactionCheckpoint
)

type compactionFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	kind       compactionFlightKind
	sourceGen  int64
	generation int64
	err        error
}

func (c *sharedCompaction) Drain() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drained = true
	if c.active == nil {
		return nil
	}
	c.active.cancel()
	return c.active.done
}

func (c *sharedCompaction) lastCompactedGen() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastCompacted
}

func builderBaseGeneration(builder *structuralBuilder) int64 {
	if builder != nil && builder.base != nil {
		return builder.base.id
	}
	return 0
}

// compactHead ensures the store head has been compacted after baseGen.
// It returns advanced=true when the caller should rebase onto the newer head,
// and advanced=false when head is already compacted at its current generation
// (or has at most one segment), so the caller should compact its own candidate.
func (c *sharedCompaction) compactHead(ctx context.Context, s *indexStore, baseGen int64) (bool, error) {
	for {
		pin, err := s.retainGeneration(headGeneration, true)
		if err != nil {
			return false, err
		}
		c.mu.Lock()
		if c.drained {
			c.mu.Unlock()
			pin.Release()
			return false, pagedview.ErrExpired
		}
		if c.lastCompacted > baseGen {
			c.mu.Unlock()
			pin.Release()
			return true, nil
		}
		if flight := c.active; flight != nil {
			c.mu.Unlock()
			pin.Release()
			if flight.kind == compactionCandidate {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-flight.done:
				}
				continue
			}
			retPin, err := c.await(ctx, s, flight)
			if err != nil {
				if flight.kind != compactionHead && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					continue
				}
				return false, err
			}
			if retPin == nil {
				return c.lastCompactedGen() > baseGen, nil
			}
			gen := retPin.Generation
			retPin.Release()
			return gen > baseGen || c.lastCompactedGen() > baseGen, nil
		}
		if pin.Generation == c.lastCompacted || len(pin.value.segments) <= 1 {
			c.mu.Unlock()
			pin.Release()
			return false, nil
		}
		flight := c.startLocked(ctx, s, pin, true, compactionHead)
		c.mu.Unlock()

		retPin, err := c.await(ctx, s, flight)
		if err != nil {
			return false, err
		}
		if retPin == nil {
			return c.lastCompactedGen() > baseGen, nil
		}
		gen := retPin.Generation
		retPin.Release()
		return gen > baseGen || c.lastCompactedGen() > baseGen, nil
	}
}

// compact joins an in-flight compaction for this store or starts one.
// Waiting callers hold no publication gate, broker slot, or database connection
// and return promptly when ctx cancels; the compaction itself runs on the store
// lifetime so one caller canceling cannot abort compaction for other waiters.
func (c *sharedCompaction) compact(ctx context.Context, s *indexStore, source *GenerationPin, freezeBeforeCopy bool) (*GenerationPin, error) {
	for {
		pin, err := source.clone()
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.drained {
			c.mu.Unlock()
			pin.Release()
			return nil, pagedview.ErrExpired
		}
		flight := c.active
		if flight != nil {
			c.mu.Unlock()
			pin.Release()
			if flight.kind == compactionCandidate {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-flight.done:
				}
				continue
			}
			retPin, err := c.await(ctx, s, flight)
			if err != nil {
				sameWork := flight.kind == compactionCheckpoint && flight.sourceGen == source.Generation
				if !sameWork && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					continue
				}
				return nil, err
			}
			return retPin, nil
		}
		flight = c.startLocked(ctx, s, pin, freezeBeforeCopy, compactionCheckpoint)
		c.mu.Unlock()
		return c.await(ctx, s, flight)
	}
}

func (c *sharedCompaction) startLocked(ctx context.Context, s *indexStore, pin *GenerationPin, freezeBeforeCopy bool, kind compactionFlightKind) *compactionFlight {
	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	flight := &compactionFlight{done: make(chan struct{}), cancel: cancel, kind: kind, sourceGen: pin.Generation}
	c.active = flight
	go func() {
		var (
			gen    int64
			runErr error
			done   bool
		)
		defer pin.Release()
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(flightCtx, "shared compaction panicked", "panic", r, "stack", string(debug.Stack()))
				runErr = fmt.Errorf("shared compaction panicked: %v", r)
			} else if !done && runErr == nil {
				runErr = errors.New("shared compaction aborted")
			}
			// c.run and its callees never acquire c.mu (a leaf lock), so
			// acquiring c.mu here after a panic in c.run cannot deadlock.
			c.mu.Lock()
			flight.generation = gen
			flight.err = runErr
			if gen > c.lastCompacted {
				c.lastCompacted = gen
			}
			if c.active == flight {
				c.active = nil
			}
			close(flight.done)
			c.mu.Unlock()
		}()
		gen, runErr = c.run(flightCtx, s, pin, freezeBeforeCopy)
		done = true
	}()
	return flight
}

func (c *sharedCompaction) await(ctx context.Context, s *indexStore, flight *compactionFlight) (*GenerationPin, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
	}
	if flight.kind == compactionCandidate {
		return nil, nil
	}
	if flight.err != nil {
		return nil, flight.err
	}
	if flight.generation == 0 {
		return nil, nil
	}
	pin, err := s.retainGeneration(flight.generation, false)
	if errors.Is(err, pagedview.ErrRevision) {
		return s.retainGeneration(headGeneration, true)
	}
	return pin, err
}

func (c *sharedCompaction) compactCandidate(ctx context.Context, s *indexStore, candidate *structuralGeneration) (packed *structuralGeneration, err error) {
	var flightCtx context.Context
	var cancel context.CancelFunc
	var flight *compactionFlight
	for {
		c.mu.Lock()
		if c.drained {
			c.mu.Unlock()
			return nil, pagedview.ErrExpired
		}
		if active := c.active; active != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-active.done:
			}
			continue
		}
		flightCtx, cancel = context.WithCancel(ctx)
		flight = &compactionFlight{done: make(chan struct{}), cancel: cancel}
		c.active = flight
		c.mu.Unlock()
		break
	}
	defer func() {
		cancel()
		c.mu.Lock()
		if c.active == flight {
			c.active = nil
		}
		close(flight.done)
		c.mu.Unlock()
	}()
	work, err := newStructuralCompaction(flightCtx, s, candidate)
	if err != nil {
		return nil, err
	}
	defer work.close()
	packed, err = work.seal(flightCtx)
	if err != nil {
		return nil, err
	}
	if len(packed.segments) > maxPublishedSegments {
		packed.close()
		return nil, pagedview.ErrBudget
	}
	return packed, nil
}

// prepareBounded compacts an oversized candidate or signals publishStructure to
// join the store's shared head compaction and rebase.
func (c *sharedCompaction) prepareBounded(ctx context.Context, s *indexStore, builder *structuralBuilder, expected int64, allowHeadCompaction bool) (*structuralGeneration, error) {
	candidate, err := builder.preparePublication(ctx, expected)
	if err != nil || len(candidate.segments) <= maxPublishedSegments {
		return candidate, err
	}
	if allowHeadCompaction && (builder.base != nil && len(builder.base.segments) > 1 || len(builder.extra) > 0) {
		candidate.close()
		return nil, errStructuralHeadCompactionNeeded
	}
	defer candidate.close()
	return c.compactCandidate(ctx, s, candidate)
}
