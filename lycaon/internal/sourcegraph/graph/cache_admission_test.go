package graph

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
)

type gatedReadLease struct {
	*lease
	entered chan struct{}
	release chan struct{}
}

func (g *gatedReadLease) Read(ctx context.Context, f File) ([]byte, error) {
	if g.entered != nil {
		close(g.entered)
	}
	if g.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-g.release:
		}
	}
	return g.lease.Read(ctx, f)
}

type growingParser struct {
	nodes int
	gate  chan struct{}
}

func (*growingParser) Version() string { return "grow-test" }

func (p *growingParser) Parse(ctx context.Context, _ File, b []byte) (Syntax, error) {
	if err := AdmitSyntax(ctx, p.nodes); err != nil {
		return Syntax{}, err
	}
	if p.gate != nil {
		select {
		case <-ctx.Done():
			return Syntax{}, ctx.Err()
		case <-p.gate:
		}
	}
	nodes := make([]Node, p.nodes)
	nodes[0] = Node{Kind: "module", Line: 1, Column: 1, End: len(b), Parent: -1}
	for i := 1; i < p.nodes; i++ {
		nodes[i] = Node{Kind: "pass_statement", Line: 1, Column: 1, End: len(b), Parent: 0}
	}
	return Syntax{Nodes: nodes}, nil
}

type limitBudget struct {
	mu    sync.Mutex
	limit int64
	held  int64
}

func (b *limitBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || b.held+n > b.limit {
		return nil, ErrLimit
	}
	b.held += n
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.held -= n
	}, nil
}

func TestConcurrentReaderAdmittedAgainstParseNeed(t *testing.T) {
	const src = "x = 1\n"
	const parsedNodes = 2 * nodeBatch
	realNeed := scratchBytes(int64(len(src)), parsedNodes)

	for _, tc := range []struct {
		name      string
		inWork    bool
		smallCap  int64
		wantSmall error
	}{
		{"finished_below_need", false, realNeed - 1, ErrLimit},
		{"finished_exact_need", false, realNeed, nil},
		{"in_work_below_need", true, realNeed - 1, ErrLimit},
		{"in_work_exact_need", true, realNeed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := NewCacheWithBudget(nil)
				defer c.Close()

				base := fixture(map[string]string{"a.py": src})
				files, err := base.Files(t.Context())
				if err != nil {
					t.Fatalf("Files: %v", err)
				}
				var parseGate chan struct{}
				if tc.inWork {
					parseGate = make(chan struct{})
				}
				p := &growingParser{nodes: parsedNodes, gate: parseGate}
				k := key{base.id.RootID, base.id.Visibility, p.Version(), files[0]}

				smallLease := &gatedReadLease{
					lease:   fixture(map[string]string{"a.py": src}),
					entered: make(chan struct{}),
					release: make(chan struct{}),
				}
				smallBudget := &limitBudget{limit: tc.smallCap}
				largeBudget := &limitBudget{limit: realNeed * 4}

				var smallErr, largeErr error
				go func() {
					item, err := c.get(t.Context(), k, p, smallLease, smallBudget)
					if item != nil {
						c.unpin(item)
					}
					smallErr = err
				}()
				<-smallLease.entered

				go func() {
					item, err := c.get(t.Context(), k, p, base, largeBudget)
					if item != nil {
						c.unpin(item)
					}
					largeErr = err
				}()
				synctest.Wait()

				close(smallLease.release)
				synctest.Wait()
				if parseGate != nil {
					close(parseGate)
					synctest.Wait()
				}

				if largeErr != nil {
					t.Fatalf("large caller err = %v, want nil", largeErr)
				}
				if !errors.Is(smallErr, tc.wantSmall) {
					t.Fatalf("small caller err = %v, want %v (realNeed=%d, smallCap=%d)", smallErr, tc.wantSmall, realNeed, tc.smallCap)
				}
				if smallBudget.held != 0 || largeBudget.held != 0 {
					t.Fatalf("leaked budget: small=%d large=%d", smallBudget.held, largeBudget.held)
				}
			})
		})
	}
}
