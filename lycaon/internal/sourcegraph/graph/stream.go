package graph

import (
	"context"
	"errors"
)

type acquired struct {
	e   *entry
	err error
}

type pendingSummary struct {
	file    File
	scratch int64
	result  chan acquired
}

func (v *summaryView) recordOmission(ctx context.Context, s *Source, o omission) error {
	v.omissions = append(v.omissions, o)
	return v.leftOut.add(ctx, s, v.packages, o)
}

type pass1Stream struct {
	s       *Source
	v       *summaryView
	defs    *pass1DefCollector
	pending []pendingSummary
	scratch int64
	workers int
}

func (p *pass1Stream) drainPending() ([]File, []acquired) {
	rest := p.pending
	p.pending = nil
	p.scratch = 0
	files := make([]File, len(rest))
	buffered := make([]acquired, len(rest))
	for i, job := range rest {
		files[i] = job.file
		buffered[i] = <-job.result
	}
	return files, buffered
}

func (p *pass1Stream) unpinRest(items []acquired) {
	for _, item := range items {
		if item.e != nil {
			p.s.cache.unpin(item.e)
		}
	}
}

func (p *pass1Stream) consume(ctx context.Context, f File, r acquired) error {
	if r.err != nil {
		switch {
		case errors.Is(r.err, errSourceChanged):
			return p.v.recordOmission(ctx, p.s, omission{f, "source_changed"})
		case errors.Is(r.err, ErrLimit):
			return p.v.recordOmission(ctx, p.s, omission{f, "resource_limit"})
		case errors.Is(r.err, errParse), errors.Is(r.err, ErrSyntax):
			return p.v.recordOmission(ctx, p.s, omission{f, "parse_error"})
		default:
			return r.err
		}
	}
	e := r.e
	if e.module.exports.file.Digest != f.Digest || e.module.exports.file.Size != f.Size {
		p.s.cache.unpin(e)
		return p.v.recordOmission(ctx, p.s, omission{f, "source_changed"})
	}
	err := p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
	p.s.cache.unpin(e)
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return p.v.recordOmission(ctx, p.s, omission{f, "resource_limit"})
		}
		return err
	}
	return nil
}

func (p *pass1Stream) retrySequential(ctx context.Context, f File, got acquired) error {
	if errors.Is(got.err, ErrLimit) {
		e, err := p.s.readSummaryPass(ctx, key{p.s.id.RootID, p.s.id.Visibility, p.s.version, f}, p.v.packages, false)
		got = acquired{e, err}
	}
	return p.consume(ctx, f, got)
}

func (p *pass1Stream) receive(ctx context.Context) error {
	job := p.pending[0]
	p.pending = p.pending[1:]
	p.scratch -= job.scratch
	r := <-job.result
	if errors.Is(r.err, ErrLimit) && p.workers > 1 {
		p.workers = 1
		files, buffered := p.drainPending()
		if err := p.retrySequential(ctx, job.file, r); err != nil {
			p.unpinRest(buffered)
			return err
		}
		for i, f := range files {
			if err := p.retrySequential(ctx, f, buffered[i]); err != nil {
				p.unpinRest(buffered[i+1:])
				return err
			}
		}
		return nil
	}
	if r.err == nil && p.workers > 1 && len(p.pending) > 0 {
		e := r.e
		if e.module.exports.file.Digest != job.file.Digest || e.module.exports.file.Size != job.file.Size {
			p.s.cache.unpin(e)
			return p.v.recordOmission(ctx, p.s, omission{job.file, "source_changed"})
		}
		err := p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
		if errors.Is(err, ErrLimit) {
			// Concurrent parses may have crowded a tight budget. Drain them,
			// switch to sequential mode, and retry copying this file's exports.
			p.workers = 1
			files, buffered := p.drainPending()
			err = p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
			p.s.cache.unpin(e)
			if err != nil {
				if errors.Is(err, ErrLimit) {
					err = p.v.recordOmission(ctx, p.s, omission{job.file, "resource_limit"})
				}
				if err != nil {
					p.unpinRest(buffered)
					return err
				}
			}
			for i, f := range files {
				if err := p.retrySequential(ctx, f, buffered[i]); err != nil {
					p.unpinRest(buffered[i+1:])
					return err
				}
			}
			return nil
		}
		p.s.cache.unpin(e)
		if err != nil {
			if errors.Is(err, ErrLimit) {
				return p.v.recordOmission(ctx, p.s, omission{job.file, "resource_limit"})
			}
			return err
		}
		return nil
	}
	return p.consume(ctx, job.file, r)
}

// streamPass1 reads each file's summary in path order, verifies its digest
// against the listing, atomically copies its exports into v (and emits
// definition rows when defs is non-nil), and releases the summary immediately.
// No summary remains pinned after pass 1.
func (s *Source) streamPass1(ctx context.Context, v *summaryView, defs *pass1DefCollector) error {
	ctx, cancel := context.WithCancel(ctx)
	p := &pass1Stream{s: s, v: v, defs: defs, workers: MaxWorkers}
	defer func() {
		cancel()
		for _, job := range p.pending {
			if result := <-job.result; result.e != nil {
				s.cache.unpin(result.e)
			}
		}
	}()

	for ord, f := range s.inventory {
		if err := s.checkpoint(ctx, ord); err != nil {
			return err
		}
		if _, ok := providers[f.Lang]; !ok {
			if err := v.recordOmission(ctx, s, omission{f, "missing_grammar"}); err != nil {
				return err
			}
			continue
		}
		if f.Size > MaxFileBytes {
			if err := v.recordOmission(ctx, s, omission{f, "oversized"}); err != nil {
				return err
			}
			continue
		}
		cost := parseBytes(f.Size)
		for len(p.pending) > 0 && (len(p.pending) >= p.workers || p.scratch+cost > 20<<20) {
			if err := p.receive(ctx); err != nil {
				return err
			}
		}
		if p.workers == 1 {
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages, false)
			if err := p.consume(ctx, f, acquired{e, err}); err != nil {
				return err
			}
			continue
		}
		if len(p.pending) == 0 {
			if e, ok, err := s.readSummaryHit(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages); ok || err != nil {
				if err := p.consume(ctx, f, acquired{e, err}); err != nil {
					return err
				}
				continue
			}
		}
		p.scratch += cost
		job := pendingSummary{f, cost, make(chan acquired, 1)}
		p.pending = append(p.pending, job)
		go func() {
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages, false)
			job.result <- acquired{e, err}
		}()
	}
	for len(p.pending) > 0 {
		if err := p.receive(ctx); err != nil {
			return err
		}
	}
	return ctx.Err()
}
