package graph

import (
	"context"
	"errors"
	"testing"
)

type denseParser struct{ countedParser }

func (p *denseParser) Parse(ctx context.Context, f File, b []byte) (Syntax, error) {
	s, err := p.countedParser.Parse(ctx, f, b)
	if err != nil {
		return Syntax{}, err
	}
	if len(b) > 1 {
		if err := AdmitSyntax(ctx, len(b)+1); err != nil {
			return Syntax{}, err
		}
		for i := range b {
			s.Nodes = append(s.Nodes, Node{Parent: 0, Line: 1, Column: i + 1, Start: i, End: i + 1, Kind: "atom"})
		}
	}
	return s, nil
}

type scratchBudget struct{ left int64 }

func (b *scratchBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n > b.left {
		return nil, ErrLimit
	}
	b.left -= n
	return func() { b.left += n }, nil
}

func TestScratchGrowthIsTransactionalAndPreservesWarmEntries(t *testing.T) {
	c := NewCacheWithBudget(nil)
	defer c.Close()
	p := &denseParser{}
	v := fixture(map[string]string{"small.py": "x"})
	files, _ := v.Files(t.Context(), ReadsPath)
	small := key{v.id.RootID, v.id.Visibility, p.Version(), files[0]}
	load := func(k key, b *scratchBudget) error {
		t.Helper()
		before := b.left
		e, err := c.get(t.Context(), k, p, v, b)
		if e != nil {
			c.unpin(e)
		}
		if b.left != before {
			t.Fatalf("scratch leak %d -> %d", before, b.left)
		}
		return err
	}
	if err := load(small, &scratchBudget{1 << 20}); err != nil {
		t.Fatalf("warm setup: %v", err)
	}
	baseline := c.Stats()
	v.data = map[string]string{"dense.py": string(make([]byte, nodeBatch))}
	files, _ = v.Files(t.Context(), ReadsPath)
	dense := key{v.id.RootID, v.id.Visibility, p.Version(), files[0]}
	initial := parseBytes(dense.file.Size)
	for _, limit := range []int64{initial - 1, initial, initial + nodeBytes*nodeBatch - 1} {
		if err := load(dense, &scratchBudget{limit}); !errors.Is(err, ErrLimit) {
			t.Fatalf("expected rejection under %d: %v", limit, err)
		}
		if err := load(small, &scratchBudget{}); !errors.Is(err, ErrLimit) {
			t.Fatalf("a resident entry was admitted without its parse scratch: %v", err)
		}
		if err := load(small, &scratchBudget{1 << 20}); err != nil {
			t.Fatalf("unrelated cache entry evicted: %v", err)
		}
		if after := c.Stats(); after.Evicted != 0 || after.Bytes != baseline.Bytes {
			t.Fatalf("cache changed on refusal: %+v", after)
		}
	}
	if p.calls.Load() != 3 {
		t.Fatalf("unexpected parse count: %d", p.calls.Load())
	}
	if err := load(dense, &scratchBudget{initial + nodeBytes*nodeBatch}); err != nil {
		t.Fatalf("growth failed at exact limit: %v", err)
	}
}
