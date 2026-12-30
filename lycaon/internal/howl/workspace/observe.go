package workspace

import (
	"context"
	"sync"
)

// Commit names a root database whose saved work may have changed.
type Commit struct {
	// Every chat and worker reading this database must hear about the commit.
	Project string
	// Database identifies the entry independently of its visible name.
	Database string
}

// OnCommit sets the function told of each commit. It runs after the writer
// has let go of the database, so a reader it wakes can open it. Set it before
// the first Capture; it must not wait for a database.
func (d *Directory) OnCommit(fn func(Commit)) { d.committed = fn }

// observer is one background read that a writer may interrupt.
type observer struct {
	interrupt context.CancelCauseFunc
	done      chan struct{}
}

// Observe holds a root database still for a background read. SQLite refuses a
// commit while any connection reads the file, so a writer cancels the returned
// context with ErrBusy and waits for release. Nothing commits in between.
func (f *Frame) Observe(ctx context.Context, e Entry) (context.Context, func(), error) {
	if e.records {
		return ctx, func() {}, nil
	}
	d := f.area.directory
	if d == nil {
		return nil, nil, ErrUnavailable
	}
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if d.usage.writers[e.Key] {
		return nil, nil, ErrBusy
	}
	ctx, interrupt := context.WithCancelCause(ctx)
	o := &observer{interrupt: interrupt, done: make(chan struct{})}
	if d.observers == nil {
		d.observers = map[string]map[*observer]bool{}
	}
	if d.observers[e.Key] == nil {
		d.observers[e.Key] = map[*observer]bool{}
	}
	d.observers[e.Key][o] = true
	return ctx, sync.OnceFunc(func() {
		d.publishMu.Lock()
		delete(d.observers[e.Key], o)
		d.publishMu.Unlock()
		close(o.done)
		interrupt(nil)
	}), nil
}

// write reserves e for one writer and ends the background reads in its way.
func (d *Directory) write(ctx context.Context, e Entry, project string) (func(), error) {
	release, err := d.acquire(ctx, e.Key)
	if err != nil {
		return nil, err
	}
	d.publishMu.Lock()
	var reading []*observer
	for o := range d.observers[e.Key] {
		reading = append(reading, o)
	}
	d.publishMu.Unlock()
	for _, o := range reading {
		o.interrupt(ErrBusy)
	}
	for _, o := range reading {
		select {
		case <-o.done:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		// An attempt counts even when its outcome is unknown.
		attempted := d.usage.attempted[e.Key]
		delete(d.usage.attempted, e.Key)
		d.publishMu.Unlock()
		release()
		if attempted && d.committed != nil {
			d.committed(Commit{Project: project, Database: e.Key})
		}
	}), nil
}
