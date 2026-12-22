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

// streamPass1 reads each file's summary in path order, verifies its digest
// against the listing, atomically copies its exports into v (and emits
// definition rows when defs is non-nil), and releases the summary immediately.
// No summary remains pinned after pass 1.
func (s *Source) streamPass1(ctx context.Context, v *summaryView, defs *pass1DefCollector) error {
	ctx, cancel := context.WithCancel(ctx)
	var pending []pendingSummary
	var scratch int64
	workers := MaxWorkers
	defer func() {
		cancel()
		for _, job := range pending {
			if result := <-job.result; result.e != nil {
				s.cache.unpin(result.e)
			}
		}
	}()

	drainPending := func() ([]File, []acquired) {
		rest := pending
		pending = nil
		scratch = 0
		files := make([]File, len(rest))
		buffered := make([]acquired, len(rest))
		for i, p := range rest {
			files[i] = p.file
			buffered[i] = <-p.result
		}
		return files, buffered
	}

	unpinRest := func(items []acquired) {
		for _, item := range items {
			if item.e != nil {
				s.cache.unpin(item.e)
			}
		}
	}

	consume := func(f File, r acquired) error {
		if r.err != nil {
			switch {
			case errors.Is(r.err, errSourceChanged):
				return v.recordOmission(ctx, s, omission{f, "source_changed"})
			case errors.Is(r.err, ErrLimit):
				return v.recordOmission(ctx, s, omission{f, "resource_limit"})
			case errors.Is(r.err, errParse), errors.Is(r.err, ErrSyntax):
				return v.recordOmission(ctx, s, omission{f, "parse_error"})
			default:
				return r.err
			}
		}
		e := r.e
		if e.module.exports.file.Digest != f.Digest || e.module.exports.file.Size != f.Size {
			s.cache.unpin(e)
			return v.recordOmission(ctx, s, omission{f, "source_changed"})
		}
		err := v.copyFileExports(ctx, s, e.module, &s.releases, defs)
		s.cache.unpin(e)
		if err != nil {
			if errors.Is(err, ErrLimit) {
				return v.recordOmission(ctx, s, omission{f, "resource_limit"})
			}
			return err
		}
		return nil
	}

	retrySequential := func(f File, got acquired) error {
		if errors.Is(got.err, ErrLimit) {
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages, false)
			got = acquired{e, err}
		}
		return consume(f, got)
	}

	receive := func() error {
		job := pending[0]
		pending = pending[1:]
		scratch -= job.scratch
		r := <-job.result
		if errors.Is(r.err, ErrLimit) && workers > 1 {
			workers = 1
			files, buffered := drainPending()
			if err := retrySequential(job.file, r); err != nil {
				unpinRest(buffered)
				return err
			}
			for i, f := range files {
				if err := retrySequential(f, buffered[i]); err != nil {
					unpinRest(buffered[i+1:])
					return err
				}
			}
			return nil
		}
		if r.err == nil && workers > 1 && len(pending) > 0 {
			e := r.e
			if e.module.exports.file.Digest != job.file.Digest || e.module.exports.file.Size != job.file.Size {
				s.cache.unpin(e)
				return v.recordOmission(ctx, s, omission{job.file, "source_changed"})
			}
			err := v.copyFileExports(ctx, s, e.module, &s.releases, defs)
			if errors.Is(err, ErrLimit) {
				// Concurrent parses may have crowded a tight budget. Drain them,
				// switch to sequential mode, and retry copying this file's exports.
				workers = 1
				files, buffered := drainPending()
				err = v.copyFileExports(ctx, s, e.module, &s.releases, defs)
				s.cache.unpin(e)
				if err != nil {
					if errors.Is(err, ErrLimit) {
						err = v.recordOmission(ctx, s, omission{job.file, "resource_limit"})
					}
					if err != nil {
						unpinRest(buffered)
						return err
					}
				}
				for i, f := range files {
					if err := retrySequential(f, buffered[i]); err != nil {
						unpinRest(buffered[i+1:])
						return err
					}
				}
				return nil
			}
			s.cache.unpin(e)
			if err != nil {
				if errors.Is(err, ErrLimit) {
					return v.recordOmission(ctx, s, omission{job.file, "resource_limit"})
				}
				return err
			}
			return nil
		}
		return consume(job.file, r)
	}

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
		for len(pending) > 0 && (len(pending) >= workers || scratch+cost > 20<<20) {
			if err := receive(); err != nil {
				return err
			}
		}
		if workers == 1 {
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages, false)
			if err := consume(f, acquired{e, err}); err != nil {
				return err
			}
			continue
		}
		if len(pending) == 0 {
			if e, ok, err := s.readSummaryHit(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages); ok || err != nil {
				if err := consume(f, acquired{e, err}); err != nil {
					return err
				}
				continue
			}
		}
		scratch += cost
		job := pendingSummary{f, cost, make(chan acquired, 1)}
		pending = append(pending, job)
		go func() {
			e, err := s.readSummaryPass(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages, false)
			job.result <- acquired{e, err}
		}()
	}
	for len(pending) > 0 {
		if err := receive(); err != nil {
			return err
		}
	}
	return ctx.Err()
}
