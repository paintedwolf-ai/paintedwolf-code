package search

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/tools"
	"runtime"
	"sync"
)

const (
	grepWorkerMaximum = 8
	grepOutputChunk   = 64 << 10
	grepEventWindow   = 2
	grepWorkerCredit  = (2*grepEventWindow+1)*grepOutputChunk + 2*4096
)

func grepWorkerCount() int { return min(max(runtime.GOMAXPROCS(0), 1), grepWorkerMaximum) }

type grepFileJob struct {
	entry         entry
	names, walked bool
	pruneChecked  bool
	events        chan grepFileEvent
	result        grepFileResult
}

type grepFileResult struct {
	err      error
	selected bool
	status   int
	stats    contentSearchStats
	json     rgStats
	stops    []tools.GrepStoppedFile
	searched int
	matched  int
}

// grepFiles limits file work and reduces its streams in traversal order.
type grepFiles struct {
	run        *grepRun
	template   grepRun
	invocation invocation
	maximum    int64
	mapped     bool
	failure    error
	abandoned  []*grepFileJob
	ctx        context.Context
	cancel     context.CancelFunc
	jobs       chan *grepFileJob
	pending    []*grepFileJob
	workers    sync.WaitGroup
	window     int
	release    func()
	buffers    *grepBuffers
}

func newGrepFiles(r *grepRun, workers int) (*grepFiles, error) {
	if err := r.inv.ctx.Err(); err != nil {
		return nil, err
	}
	workers = min(max(workers, 1), grepWorkerMaximum)
	if memory := r.inv.owners.Revisions.Memory; memory != nil {
		workers = min(workers, max(1, int((memory.AvailableWorking()/2-grepOutputChunk)/grepWorkerCredit)))
	}
	ctx, cancel := context.WithCancel(r.inv.ctx)
	p := &grepFiles{run: r, template: *r, invocation: *r.inv, maximum: r.inv.out.maximum, mapped: r.inv.out.mappings != nil, ctx: ctx, cancel: cancel, jobs: make(chan *grepFileJob, workers), window: workers * 2}
	p.invocation.out, p.invocation.stderr, p.invocation.releases, p.invocation.pins = nil, nil, nil, nil
	p.invocation.pinReleases = nil
	p.template.inv, p.template.walker, p.template.files = nil, nil, nil
	if r.json != nil {
		p.template.json = &rgJSON{started: r.json.started}
	}
	if memory := r.inv.owners.Revisions.Memory; memory != nil {
		release, err := memory.Reserve(ctx, int64((p.window*grepEventWindow+workers+1)*grepOutputChunk+p.window*4096))
		if err != nil {
			cancel()
			return nil, err
		}
		p.release = release
	}
	p.buffers = newGrepBuffers(p.window*grepEventWindow + workers + 1)
	for range workers {
		p.workers.Add(1)
		go p.worker()
	}
	return p, nil
}

func (p *grepFiles) submit(e entry, names, walked, pruneChecked bool) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	job := &grepFileJob{entry: e, names: names, walked: walked, pruneChecked: pruneChecked, events: make(chan grepFileEvent, grepEventWindow)}
	select {
	case <-p.ctx.Done():
		return p.ctx.Err()
	case p.jobs <- job:
		p.pending = append(p.pending, job)
	}
	if len(p.pending) >= p.window {
		return p.next()
	}
	return nil
}

func (p *grepFiles) next() (finalErr error) {
	job := p.pending[0]
	finished := false
	defer func() {
		if finalErr != nil {
			p.failure = finalErr
			p.cancel()
			if !finished {
				p.abandoned = append(p.abandoned, job)
			}
		}
	}()
	p.pending = p.pending[1:]
	base := p.run.inv.out.written
	if err := p.run.inv.out.flush(); err != nil {
		return err
	}
	for {
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		case event, ok := <-job.events:
			if !ok {
				finished = true
				p.run.selected = p.run.selected || job.result.selected
				p.run.inv.status = max(p.run.inv.status, job.result.status)
				p.run.stops = append(p.run.stops, job.result.stops...)
				p.run.searched += job.result.searched
				p.run.matched += job.result.matched
				p.addStats(job.result)
				if job.result.err != nil {
					return job.result.err
				}
				return p.run.inv.out.drain()
			}
			err := p.apply(event, base)
			p.buffers.put(event.bytes)
			if err != nil {
				return err
			}
		}
	}
}

func (p *grepFiles) addStats(result grepFileResult) {
	stats := &p.run.index.stats
	stats.candidates += result.stats.candidates
	stats.eligible += result.stats.eligible
	stats.captured += result.stats.captured
	stats.pruned += result.stats.pruned
	stats.learned += result.stats.learned
	if p.run.json != nil {
		p.run.json.total.add(result.json)
	}
}

func (r *grepRun) flushFiles() error {
	if r.files == nil {
		return nil
	}
	if r.files.failure != nil {
		return r.files.failure
	}
	for len(r.files.pending) > 0 {
		if err := r.files.next(); err != nil {
			return err
		}
	}
	return nil
}

func (p *grepFiles) finish(err error) error {
	if drainErr := p.run.flushFiles(); drainErr != nil {
		err = drainErr
	}
	if err == nil {
		err = p.ctx.Err()
	}
	p.cancel()
	close(p.jobs)
	p.workers.Wait()
	for _, job := range append(p.pending, p.abandoned...) {
		p.addStats(job.result)
		p.discard(job)
	}
	p.pending, p.abandoned = nil, nil
	p.buffers.clear()
	if p.release != nil {
		p.release()
	}
	if errors.Is(err, errQuietMatch) {
		p.run.stopped = true
		return nil
	}
	return err
}

func (p *grepFiles) discard(job *grepFileJob) {
	for {
		select {
		case event, ok := <-job.events:
			if !ok {
				return
			}
			p.buffers.put(event.bytes)
			if event.release != nil {
				event.release()
			}
		default:
			return
		}
	}
}

func (p *grepFiles) worker() {
	defer p.workers.Done()
	inv := p.invocation
	inv.ctx = p.ctx
	walker := newWalker(&inv)
	defer walker.close()
	frame := new(grepWorkerFrame)
	for {
		if p.ctx.Err() != nil {
			return
		}
		select {
		case <-p.ctx.Done():
			return
		case job, ok := <-p.jobs:
			if !ok {
				return
			}
			p.search(job, walker, frame)
		}
	}
}

// grepWorkerFrame is one worker's search state, rewritten for each file so a
// wide tree does not allocate an invocation and a run per file.
type grepWorkerFrame struct {
	inv   invocation
	local grepRun
}

func (p *grepFiles) search(job *grepFileJob, walker *walker, frame *grepWorkerFrame) {
	defer close(job.events)
	frame.inv = p.invocation
	inv := &frame.inv
	inv.ctx, inv.pins, inv.flushedPins, inv.releases = p.ctx, nil, 0, nil
	inv.pinReleases = nil
	defer inv.closePins()
	inv.status = 0
	writer := &grepFileWriter{sink: &grepEventSink{ctx: p.ctx, events: job.events, buffers: p.buffers}}
	defer writer.close()
	inv.stderr = writer.errorWriter()
	inv.out = newOutput(p.ctx, writer, p.maximum)
	if !p.mapped {
		inv.out.mappings = nil
	}
	inv.out.beforeWrite = func() error {
		if len(inv.pins) == 0 {
			return nil
		}
		pins, releases := inv.pins, inv.pinReleases
		inv.pins, inv.pinReleases = nil, nil
		release := func() {
			for _, close := range releases {
				close()
			}
		}
		if err := writer.send(grepFileEvent{pins: pins, release: release}); err != nil {
			release()
			return err
		}
		return nil
	}
	frame.local = p.template
	local := &frame.local
	local.inv, local.walker, local.files = inv, walker, nil
	local.selection.inv = inv
	local.selected, local.stopped = false, false
	local.stops, local.searched, local.matched = nil, 0, 0
	local.index.stats = contentSearchStats{}
	if local.json != nil {
		local.json = &rgJSON{started: local.json.started}
	}
	var err error
	if job.pruneChecked {
		err = local.searchUnpruned(job.entry, job.names, job.walked)
	} else {
		err = local.searchFileLive(job.entry, job.names, job.walked)
	}
	if drained := inv.out.drain(); err == nil {
		err = drained
	}
	if flushErr := inv.out.flush(); err == nil {
		err = flushErr
	}
	if flushErr := writer.flush(); err == nil {
		err = flushErr
	}
	if pinErr := inv.out.beforeWrite(); err == nil {
		err = pinErr
	}
	for _, release := range inv.releases {
		release()
	}
	job.result = grepFileResult{err: err, selected: local.selected, status: inv.status, stats: local.index.stats,
		stops: local.stops, searched: local.searched, matched: local.matched}
	if local.json != nil {
		job.result.json = local.json.total
	}
}
