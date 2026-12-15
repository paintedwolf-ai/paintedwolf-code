package graph

import (
	"context"
	"slices"
)

// CallTarget uses the full declaration range from repomap.DefinitionSpan,
// not a name token or line number. Byte ranges are zero-based and half-open.
// Digest is the lowercase SHA-256 of the captured file, including overlays.
type CallTarget struct {
	Path, Digest, Language, Name string
	StartByte, EndByte           int
}

// CallSite spans the full invocation. Line and UTF-8 byte Column are one-based.
// Candidates associate a possible target with a site without proving an edge.
type CallSite struct {
	ID, CallerID, TargetID, Path, Digest, Language string
	StartByte, EndByte, Line, Column               int
}

// CallResult describes only the single root and authorized view in Scope.
// Complete is false for missing evidence, even if both slices are empty.
type CallResult struct {
	Scope                          Identity
	TargetID                       string
	Resolved, Candidates           []CallSite
	Complete, Ambiguous, Truncated bool
	Reason                         string
}

// Keep compact references to the same bindings that emit the graph relations.
// No lookup by spelling and no independent resolver or second syntax walk.
type observedCall struct {
	doc       *document
	node      int
	target    string
	candidate bool
}

func (d *document) observe(i int, b binding, candidate bool) {
	if a := d.analysis; a.request["calls"] {
		a.observed = append(a.observed, observedCall{d, i, b.id(), candidate})
	}
}

type callIndex struct {
	byDeclaration map[CallTarget]string
	byID          map[string]*CallResult
	partial       bool
}

// PrepareCalls performs bounded graph work only on the caller's background
// preparation path. Use a pinned View with a cheap Validate method. The owner
// must Close the Source on cancellation, eviction or replacement.
func (s *Source) PrepareCalls(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.valid(ctx); err != nil {
		return err
	}
	if s.calls != nil {
		return nil
	}
	if err := s.list(ctx); err != nil {
		return err
	}
	if err := s.analyze(ctx, closure([]string{"calls"})); err != nil {
		return err
	}
	a := s.live
	size := int64(512) + int64(len(a.observed))*512
	for _, d := range a.docs {
		size += int64(len(d.definitions)) * 640
	}
	mark := len(s.releases)
	if err := s.charge(ctx, size); err != nil {
		return err
	}
	index, err := a.callIndex(ctx)
	if err == nil {
		err = s.valid(ctx)
	}
	if err != nil {
		s.rollback(mark)
		return err
	}
	s.calls = index
	return nil
}

func (a *analysis) callIndex(ctx context.Context) (*callIndex, error) {
	x := &callIndex{byDeclaration: map[CallTarget]string{}, byID: map[string]*CallResult{}, partial: a.incomplete || len(a.omissions) != 0}
	for k, count := range a.counts {
		if count.partial && (k.relation == "calls" || k.relation == "definitions" || k.relation == "call_candidates") {
			x.partial = true
		}
	}
	for _, d := range a.docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := d.unit.file
		if d.unit.malformed || d.unit.recoveredPublic {
			x.partial = true
			continue
		}
		for i, b := range d.definitions {
			if i == 0 || b.kind != "function" {
				continue
			}
			n := d.unit.nodes[i]
			if n.End <= n.Start {
				x.partial = true
				continue
			}
			target := CallTarget{f.Path, f.Digest, f.Lang, b.name, n.Start, n.End}
			if _, known := x.byDeclaration[target]; known {
				x.byDeclaration[target] = ""
				continue
			}
			x.byDeclaration[target] = b.id()
			x.byID[b.id()] = &CallResult{TargetID: b.id()}
		}
	}
	for _, c := range a.observed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r := x.byID[c.target]
		if r == nil {
			continue
		}
		d := c.doc
		f, n := d.unit.file, d.unit.nodes[c.node]
		if n.End <= n.Start {
			x.partial = true
			continue
		}
		site := CallSite{d.ids[c.node], d.ids[d.owner[c.node]], c.target, f.Path, f.Digest, f.Lang, n.Start, n.End, n.Line, n.Column}
		if c.candidate {
			r.Candidates = append(r.Candidates, site)
		} else {
			r.Resolved = append(r.Resolved, site)
		}
	}
	return x, nil
}

// ValidateCalls must also be checked at delivery. Changes of root incarnation,
// revision, visibility or overlay require a new source. Pre-edit evidence can
// only be delivered while its original capture remains authorized.
func (s *Source) ValidateCalls(ctx context.Context, scope Identity) error {
	if !s.mu.TryLock() {
		return ErrLimit
	}
	defer s.mu.Unlock()
	if scope != s.id || s.calls == nil {
		return ErrRevoked
	}
	return s.valid(ctx)
}

// MaxCallSites bounds foreground work, including candidate copies.
const MaxCallSites = 256

// LookupCalls never enumerates files, parses, waits on a preparation, or
// retries. A busy source is an incomplete observation. Callers must never mix
// roots or use a same-name declaration as a replacement for a missing target.
func (s *Source) LookupCalls(ctx context.Context, scope Identity, target CallTarget, limit int) (CallResult, error) {
	if err := ctx.Err(); err != nil {
		return CallResult{}, err
	}
	if !s.mu.TryLock() {
		return CallResult{Reason: "busy"}, nil
	}
	defer s.mu.Unlock()
	if scope != s.id {
		return CallResult{}, ErrRevoked
	}
	if err := s.valid(ctx); err != nil {
		return CallResult{}, err
	}
	if limit < 1 || limit > MaxCallSites {
		return CallResult{}, ErrLimit
	}
	r := CallResult{Scope: scope}
	switch {
	case s.calls == nil:
		r.Reason = "unprepared"
	case target.Path == "" || target.Name == "" || len(target.Digest) != 64 || target.StartByte < 0 || target.EndByte <= target.StartByte:
		r.Reason = "invalid_target"
	case providers[target.Language].calls == "":
		r.Reason = "unsupported"
	default:
		r = s.calls.lookup(scope, target, limit)
	}
	if err := s.valid(ctx); err != nil {
		return CallResult{}, err
	}
	return r, nil
}

func (x *callIndex) lookup(scope Identity, target CallTarget, limit int) CallResult {
	id, ok := x.byDeclaration[target]
	if !ok {
		return CallResult{Scope: scope, Reason: "unknown_target"}
	}
	if id == "" {
		return CallResult{Scope: scope, Reason: "ambiguous_target", Ambiguous: true}
	}
	r := *x.byID[id]
	r.Scope = scope
	r.Ambiguous = len(r.Candidates) != 0
	r.Truncated = len(r.Resolved)+len(r.Candidates) > limit
	r.Resolved = slices.Clone(r.Resolved[:min(limit, len(r.Resolved))])
	r.Candidates = slices.Clone(r.Candidates[:min(limit-len(r.Resolved), len(r.Candidates))])
	_, status, _ := capability(target.Language, "calls")
	switch {
	case r.Truncated:
		r.Reason = "site_limit"
	case r.Ambiguous:
		r.Reason = "ambiguous_calls"
	case x.partial:
		r.Reason = "partial_analysis"
	case status != "supported":
		r.Reason = "partial_language"
	default:
		r.Complete = true
	}
	return r
}
