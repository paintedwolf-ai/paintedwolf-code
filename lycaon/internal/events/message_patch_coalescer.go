package events

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

type messagePatchCoalescer struct {
	hub    EventHub
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
	// pending is keyed by project, session, and message.
	pending map[string]patchPending
	timers  map[string]*time.Timer
	// inFlight tracks active deliveries (both timer-triggered and flushSession)
	// per session so concurrent flushSession calls wait for them before a
	// trailing idle event can overtake a patch.
	inFlight     map[string]int
	inFlightCond *sync.Cond
	// onTimerFire is an optional test hook run by timer callbacks before flush acquires mu.
	onTimerFire func()
}

type patchPending struct {
	key PublishKey
	ev  api.MessageEvent
}

func newMessagePatchCoalescer(hub EventHub) *messagePatchCoalescer {
	c := &messagePatchCoalescer{
		hub:      hub,
		pending:  make(map[string]patchPending),
		timers:   make(map[string]*time.Timer),
		inFlight: make(map[string]int),
	}
	c.inFlightCond = sync.NewCond(&c.mu)
	return c
}

func messagePatchKey(key PublishKey, msgID string) string {
	return fmt.Sprintf("%s:%s:%s", key.Project, key.Session, msgID)
}

func (c *messagePatchCoalescer) schedule(ctx context.Context, key PublishKey, ev api.MessageEvent) {
	if c == nil || c.hub == nil || ev.Message.ID == "" {
		return
	}
	patchKey := messagePatchKey(key, ev.Message.ID)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}

	c.pending[patchKey] = patchPending{key: key, ev: ev}
	if timer, ok := c.timers[patchKey]; ok {
		if timer.Stop() {
			c.wg.Done()
		}
	}
	// Deferred patches remain deliverable after the turn is canceled.
	flushCtx := context.WithoutCancel(ctx)
	onFire := c.onTimerFire
	c.wg.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(DebounceMessagePatch, func() {
		defer c.wg.Done()
		if onFire != nil {
			onFire()
		}
		c.flush(flushCtx, patchKey, timer)
	})
	c.timers[patchKey] = timer
}

func (c *messagePatchCoalescer) flush(ctx context.Context, patchKey string, timer *time.Timer) {
	c.mu.Lock()
	if current, ok := c.timers[patchKey]; !ok || current != timer {
		c.mu.Unlock()
		return
	}
	entry, ok := c.pending[patchKey]
	if !ok {
		delete(c.timers, patchKey)
		c.mu.Unlock()
		return
	}
	delete(c.pending, patchKey)
	delete(c.timers, patchKey)
	sessionID := entry.key.Session
	c.inFlight[sessionID]++
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.inFlight[sessionID]--
		if c.inFlight[sessionID] <= 0 {
			delete(c.inFlight, sessionID)
		}
		if c.inFlightCond != nil {
			c.inFlightCond.Broadcast()
		}
		c.mu.Unlock()
	}()
	c.deliver(ctx, entry)
}

// flushSession publishes pending patches for sessionID now and waits for any
// in-flight delivery for sessionID to complete before returning.
func (c *messagePatchCoalescer) flushSession(ctx context.Context, sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	var entries []patchPending
	for key, entry := range c.pending {
		if entry.key.Session != sessionID {
			continue
		}
		entries = append(entries, entry)
		if timer, ok := c.timers[key]; ok {
			if timer.Stop() {
				c.wg.Done()
			}
			delete(c.timers, key)
		}
		delete(c.pending, key)
	}
	ownInFlight := len(entries) > 0
	if ownInFlight {
		c.inFlight[sessionID]++
	}
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()

	if ownInFlight {
		func() {
			defer func() {
				c.mu.Lock()
				c.inFlight[sessionID]--
				if c.inFlight[sessionID] <= 0 {
					delete(c.inFlight, sessionID)
				}
				if c.inFlightCond != nil {
					c.inFlightCond.Broadcast()
				}
				c.mu.Unlock()
			}()
			for _, entry := range entries {
				c.deliver(ctx, entry)
			}
		}()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight[sessionID] == 0 {
		return
	}
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		if c.inFlightCond != nil {
			c.inFlightCond.Broadcast()
		}
		c.mu.Unlock()
	})
	defer stop()
	for c.inFlight[sessionID] > 0 && ctx.Err() == nil {
		c.inFlightCond.Wait()
	}
}

func (c *messagePatchCoalescer) deliver(ctx context.Context, entry patchPending) {
	logPublishFailure(ctx, "PublishMessagePatch", api.EventTopicMessage, c.hub.Publish(ctx, api.EventTopicMessage, entry.key, entry.ev))
}

func (c *messagePatchCoalescer) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, timer := range c.timers {
		if timer.Stop() {
			c.wg.Done()
		}
	}
	clear(c.timers)
	clear(c.pending)
}
