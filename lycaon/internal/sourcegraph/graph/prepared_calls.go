package graph

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// PreparedCalls contains only detached declaration and call evidence. A fresh
// validator must establish that the full pinned manifest is still authorized,
// both during lookup and when delivering a selection to its caller.
type PreparedCalls struct {
	mu      sync.RWMutex
	index   *callIndex
	scope   Identity
	release func()
	bytes   int64
}

// DetachCalls reserves the entire immutable copy before allocating it. The
// budget and its release function must belong to the durable cache, independent
// of any view, parser or capture build. The caller still closes the Source.
func (s *Source) DetachCalls(ctx context.Context, scope Identity, retained relation.Budget) (*PreparedCalls, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if scope != s.id || s.calls == nil {
		return nil, ErrRevoked
	}
	if err := s.valid(ctx); err != nil {
		return nil, err
	}
	if retained == nil {
		return nil, ErrLimit
	}
	n, err := s.calls.detachedBytes(ctx, scope)
	if err != nil {
		return nil, err
	}
	free, err := retained.Reserve(ctx, scope.RootID, n)
	if err != nil {
		return nil, err
	}
	if free == nil {
		return nil, ErrLimit
	}
	idx, err := s.calls.detach(ctx)
	if err == nil {
		err = s.valid(ctx)
	}
	if err != nil {
		free()
		return nil, err
	}
	id := Identity{RootID: strings.Clone(scope.RootID), Label: strings.Clone(scope.Label), SnapshotID: strings.Clone(scope.SnapshotID), Visibility: strings.Clone(scope.Visibility)}
	return &PreparedCalls{scope: id, index: idx, release: free, bytes: n}, nil
}

// Include map slack, string allocations and two independently sized site
// arrays per result. No strings may retain a larger source backing allocation.
func (x *callIndex) detachedBytes(ctx context.Context, scope Identity) (int64, error) {
	n := int64(1024)
	charge := func(overhead int64, fields ...string) bool {
		n += overhead
		for _, s := range fields {
			if len(s) > MaxFileBytes {
				return false
			}
			n += int64(len(s))
		}
		return n <= MaxRootBytes
	}
	if !charge(0, scope.RootID, scope.Label, scope.SnapshotID, scope.Visibility) {
		return 0, ErrLimit
	}
	for t, id := range x.byDeclaration {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !charge(384, t.Path, t.Digest, t.Language, t.Name, id) {
			return 0, ErrLimit
		}
	}
	for id, r := range x.byID {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !charge(512, id, r.TargetID) || len(r.Resolved)+len(r.Candidates) > MaxCallSites {
			return 0, ErrLimit
		}
		for _, sites := range [][]CallSite{r.Resolved, r.Candidates} {
			for _, v := range sites {
				if !charge(384, v.ID, v.CallerID, v.TargetID, v.Path, v.Digest, v.Language) {
					return 0, ErrLimit
				}
			}
		}
	}
	return n, ctx.Err()
}

func (x *callIndex) detach(ctx context.Context) (*callIndex, error) {
	y := &callIndex{partial: x.partial, byDeclaration: make(map[CallTarget]string, len(x.byDeclaration)), byID: make(map[string]*CallResult, len(x.byID))}
	for t, id := range x.byDeclaration {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t.Path, t.Digest, t.Language, t.Name = strings.Clone(t.Path), strings.Clone(t.Digest), strings.Clone(t.Language), strings.Clone(t.Name)
		y.byDeclaration[t] = strings.Clone(id)
	}
	for id, r := range x.byID {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Scope, completeness and reason are selected on each lookup. Never
		// retain a reader's authority or conclusion in the detached index.
		detached := *r
		detached.Scope, detached.Complete, detached.Reason = Identity{}, false, ""
		detached.TargetID = strings.Clone(r.TargetID)
		detached.Resolved = detachSites(r.Resolved)
		detached.Candidates = detachSites(r.Candidates)
		y.byID[strings.Clone(id)] = &detached
	}
	return y, ctx.Err()
}

func detachSites(sites []CallSite) []CallSite {
	if sites == nil {
		return nil
	}
	out := make([]CallSite, len(sites))
	for i, s := range sites {
		s.ID, s.CallerID, s.TargetID = strings.Clone(s.ID), strings.Clone(s.CallerID), strings.Clone(s.TargetID)
		s.Path, s.Digest, s.Language = strings.Clone(s.Path), strings.Clone(s.Digest), strings.Clone(s.Language)
		out[i] = s
	}
	return out
}

func (p *PreparedCalls) RetainedBytes() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.bytes
}

func (p *PreparedCalls) Close() error {
	p.mu.Lock()
	free := p.release
	p.index, p.scope, p.release, p.bytes = nil, Identity{}, nil, 0
	p.mu.Unlock()
	if free != nil {
		free()
	}
	return nil
}

func (p *PreparedCalls) live(scope Identity) error {
	if !p.mu.TryRLock() {
		return ErrLimit
	}
	defer p.mu.RUnlock()
	if p.index == nil || scope != p.scope {
		return ErrRevoked
	}
	return nil
}

func (p *PreparedCalls) ValidateCalls(ctx context.Context, scope Identity, validate func(context.Context, Identity) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if validate == nil {
		return ErrRevoked
	}
	if err := p.live(scope); err != nil {
		return err
	}
	if err := validate(ctx, scope); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.live(scope)
}

func (p *PreparedCalls) LookupCalls(ctx context.Context, scope Identity, target CallTarget, limit int, validate func(context.Context, Identity) error) (CallResult, error) {
	if err := p.ValidateCalls(ctx, scope, validate); err != nil {
		return CallResult{}, err
	}
	if !p.mu.TryRLock() {
		return CallResult{Reason: "busy"}, nil
	}
	if p.index == nil {
		p.mu.RUnlock()
		return CallResult{}, ErrRevoked
	}
	result, err := p.index.result(scope, target, limit)
	p.mu.RUnlock()
	if err != nil {
		return CallResult{}, err
	}
	if err := p.ValidateCalls(ctx, scope, validate); err != nil {
		return CallResult{}, err
	}
	return result, nil
}
