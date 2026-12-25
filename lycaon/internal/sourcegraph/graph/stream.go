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
	return v.leftOut.add(ctx, s, v.layout, o)
}

type pass1Stream struct {
	s       *Source
	v       *summaryView
	defs    *pass1DefCollector
	pending []pendingSummary
	scratch int64
	workers int
}

// releasePending waits for the reads already started and gives up their
// results, so files read from here on meet the budget they would have met one
// at a time. A later file that finished first cannot exclude an earlier one.
func (p *pass1Stream) releasePending() []File {
	rest := p.pending
	p.pending = nil
	p.scratch = 0
	files := make([]File, len(rest))
	for i, job := range rest {
		files[i] = job.file
		if got := <-job.result; got.e != nil {
			p.s.cache.unpin(got.e)
		}
	}
	return files
}

func (p *pass1Stream) consume(ctx context.Context, f File, r acquired) error {
	if r.err != nil {
		switch {
		case errors.Is(r.err, ErrSourceChanged):
			return p.v.recordOmission(ctx, p.s, omission{file: f, reason: "source_changed"})
		case errors.Is(r.err, ErrLimit):
			return p.v.recordOmission(ctx, p.s, omission{file: f, reason: "resource_limit"})
		case errors.Is(r.err, errParse), errors.Is(r.err, ErrSyntax):
			return p.v.recordOmission(ctx, p.s, omission{file: f, reason: "parse_error"})
		default:
			return r.err
		}
	}
	e := r.e
	if e.module.exports.file.Digest != f.Digest || e.module.exports.file.Size != f.Size {
		p.s.cache.unpin(e)
		return p.v.recordOmission(ctx, p.s, omission{file: f, reason: "source_changed"})
	}
	err := p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
	p.s.cache.unpin(e)
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return p.v.recordOmission(ctx, p.s, omission{file: f, reason: "resource_limit"})
		}
		return err
	}
	return nil
}

func (p *pass1Stream) readSequential(ctx context.Context, f File) error {
	e, err := p.s.readSummaryPass(ctx, key{p.s.id.RootID, p.s.id.Visibility, p.s.version, f}, p.v.layout, false)
	return p.consume(ctx, f, acquired{e, err})
}

func (p *pass1Stream) readAllSequential(ctx context.Context, files []File) error {
	for _, f := range files {
		if err := p.readSequential(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass1Stream) receive(ctx context.Context) error {
	job := p.pending[0]
	p.pending = p.pending[1:]
	p.scratch -= job.scratch
	r := <-job.result
	if r.err == nil && p.workers > 1 {
		// This file was read before the exports of the files ahead of it were
		// charged. Admit it as a read made now would be.
		if err := p.s.admitSummary(ctx, r.e); err != nil {
			p.s.cache.unpin(r.e)
			r = acquired{err: err}
		}
	}
	if errors.Is(r.err, ErrLimit) && p.workers > 1 {
		p.workers = 1
		files := p.releasePending()
		if err := p.readSequential(ctx, job.file); err != nil {
			return err
		}
		return p.readAllSequential(ctx, files)
	}
	if r.err == nil && p.workers > 1 && len(p.pending) > 0 {
		e := r.e
		if e.module.exports.file.Digest != job.file.Digest || e.module.exports.file.Size != job.file.Size {
			p.s.cache.unpin(e)
			return p.v.recordOmission(ctx, p.s, omission{file: job.file, reason: "source_changed"})
		}
		err := p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
		if errors.Is(err, ErrLimit) {
			// Concurrent parses may have crowded a tight budget. Release them,
			// switch to sequential mode, and retry copying this file's exports.
			p.workers = 1
			files := p.releasePending()
			err = p.v.copyFileExports(ctx, p.s, e.module, &p.v.releases, p.defs)
			p.s.cache.unpin(e)
			if err != nil {
				if errors.Is(err, ErrLimit) {
					err = p.v.recordOmission(ctx, p.s, omission{file: job.file, reason: "resource_limit"})
				}
				if err != nil {
					return err
				}
			}
			return p.readAllSequential(ctx, files)
		}
		p.s.cache.unpin(e)
		if err != nil {
			if errors.Is(err, ErrLimit) {
				return p.v.recordOmission(ctx, p.s, omission{file: job.file, reason: "resource_limit"})
			}
			return err
		}
		return nil
	}
	return p.consume(ctx, job.file, r)
}

// run reads each file's summary in path order, verifies its digest
// against the listing, atomically copies its exports into v (and emits
// definition rows when defs is non-nil), and releases the summary immediately.
// No summary remains pinned after pass 1.
func (p *pass1Stream) run(ctx context.Context) error {
	s, v := p.s, p.v
	ctx, cancel := context.WithCancel(ctx)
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
			if err := v.recordOmission(ctx, s, omission{file: f, reason: "missing_grammar"}); err != nil {
				return err
			}
			continue
		}
		if f.Size > MaxFileBytes {
			if err := v.recordOmission(ctx, s, omission{file: f, reason: "oversized"}); err != nil {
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
			if err := p.readSequential(ctx, f); err != nil {
				return err
			}
			continue
		}
		if len(p.pending) == 0 {
			if e, ok, err := s.readSummaryHit(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.layout); ok || err != nil {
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
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.layout, false)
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
