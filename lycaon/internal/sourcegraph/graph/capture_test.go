package graph

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

type captures struct {
	*lease
	checks, captures atomic.Int64
	denyAt           int64
	retireAt         int64
	retire           func()
}

func (v *captures) Validate(ctx context.Context) error {
	if v.checks.Add(1) == v.denyAt {
		v.revoked.Store(true)
	}
	return v.lease.Validate(ctx)
}

func (v *captures) ValidateCapture(ctx context.Context, f File) error {
	if v.captures.Add(1) == v.retireAt {
		v.retire()
	}
	if _, ok := v.data[f.Path]; !ok {
		return ErrRevoked
	}
	return ctx.Err()
}

func TestCapturedAuthorityScalesByChunksAndRejectsRevokedResults(t *testing.T) {
	for _, table := range []string{"calls", "nodes"} {
		t.Run(table, func(t *testing.T) {
			const n = authorityChunk*2 + 3
			files := map[string]string{}
			for i := 0; i < n; i++ {
				files[fmt.Sprintf("a%d.py", i)] = "one"
			}
			c := NewCacheWithBudget(nil)
			defer c.Close()
			p := &countedParser{}
			for _, test := range []struct {
				id    string
				deny  int64
				calls int64
			}{{"cold", 0, n}, {"warm", 0, n}, {"during reuse", 2, n}, {"publication", 4, n}, {"another authority", 0, n}} {
				v := &captures{lease: fixture(files), denyAt: test.deny}
				v.id.SnapshotID = test.id
				if test.id == "another authority" {
					v.id.Visibility = "other"
				}
				s := NewSourceWithBudget(c, v, p, c.memory.external)
				got, err := s.Load(t.Context(), []string{table})
				s.Close()
				if test.deny != 0 {
					if !errors.Is(err, ErrRevoked) || got.Tables != nil || v.checks.Load() != test.deny {
						t.Fatalf("%s leaked after authority change: %v, checks %d", test.id, err, v.checks.Load())
					}
				} else if err != nil || got.ID != test.id || v.checks.Load() != 4 {
					t.Fatalf("%s: %v, id %q, lease checks %d", test.id, err, got.ID, v.checks.Load())
				}
				if p.calls.Load() != test.calls {
					t.Fatalf("%s: parses %d want %d", test.id, p.calls.Load(), test.calls)
				}
			}
		})
	}
}

func TestCapturedAuthorityRetirementDuringPin(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, retireAt := range []int64{1, 2} {
			c := NewCacheWithBudget(nil)
			p := &countedParser{}
			v := &captures{lease: fixture(map[string]string{"a.py": "one"})}
			if warm {
				s := NewSourceWithBudget(c, v, p, c.memory.external)
				_, err := s.Load(t.Context(), []string{"nodes"})
				s.Close()
				if err != nil {
					t.Fatalf("warm source: %v", err)
				}
				v.id.SnapshotID = "two"
			}
			v.retireAt = retireAt
			v.captures.Store(0)
			v.retire = func() { _ = c.Close() }
			s := NewSourceWithBudget(c, v, p, c.memory.external)
			got, err := s.Load(t.Context(), []string{"nodes"})
			s.Close()
			if !errors.Is(err, ErrRevoked) || got.Tables != nil || c.Stats().Bytes != 0 {
				t.Fatalf("retire pin warm=%v at=%d: %v stats=%+v", warm, retireAt, err, c.Stats())
			}
			c.Close()
		}
	}
}
