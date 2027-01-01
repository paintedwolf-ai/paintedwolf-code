package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type lease struct {
	id         Identity
	data       map[string]string
	revoked    atomic.Bool
	reads      atomic.Int64
	incomplete bool
}

func fixture(files map[string]string) *lease {
	return &lease{id: Identity{RootID: "root", SnapshotID: "one", Label: "Draft", Visibility: "owner"}, data: files}
}
func (l *lease) Identity() Identity { return l.id }
func (l *lease) Files(_ context.Context, _ Reads) ([]File, error) {
	var files []File
	for path, src := range l.data {
		files = append(files, File{Path: path, Lang: "python", Size: int64(len(src)), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(src)))})
	}
	if l.incomplete {
		return files, ErrInventoryPartial
	}
	return files, nil
}
func (l *lease) Read(ctx context.Context, f File) ([]byte, error) {
	l.reads.Add(1)
	return []byte(l.data[f.Path]), l.Validate(ctx)
}
func (l *lease) Validate(context.Context) error {
	if l.revoked.Load() {
		return ErrRevoked
	}
	return nil
}
func (l *lease) PythonPackageMarker(_ context.Context, dir string) (PackageMarker, error) {
	if _, ok := l.data[dir+"/__init__.py"]; ok {
		return PackageMarkerPresent, nil
	}
	return PackageMarkerAbsent, nil
}

type countedParser struct {
	gate             chan struct{}
	noninterruptible bool
	calls            atomic.Int64
}

func (*countedParser) Version() string { return "test" }
func (p *countedParser) Parse(ctx context.Context, _ File, b []byte) (Syntax, error) {
	p.calls.Add(1)
	if p.gate != nil {
		if p.noninterruptible {
			ctx = context.WithoutCancel(ctx)
		}
		select {
		case <-ctx.Done():
			return Syntax{}, ctx.Err()
		case <-p.gate:
		}
	}
	return Syntax{Nodes: []Node{{Kind: "module", Line: 1, Column: 1, End: len(b), Parent: -1}}}, nil
}

// Whoever caused a parse, every reader that lists the same bytes is served by
// it, and a reader is refused only by its own view.
func TestOneParsePerContentServesEveryReader(t *testing.T) {
	c := NewCacheWithBudget(nil)
	p := &countedParser{}
	readers := map[string]*lease{}
	for _, name := range []string{"person", "agent", "another chat"} {
		v := fixture(map[string]string{"a.py": "one"})
		v.id = Identity{RootID: name, Label: name, SnapshotID: name, Visibility: name}
		readers[name] = v
	}
	load := func(name string) error {
		t.Helper()
		v := readers[name]
		files, _ := v.Files(t.Context(), ReadsPath)
		got, err := c.get(t.Context(), key{p.Version(), files[0]}, p, v, nil)
		if got != nil {
			defer c.unpin(got)
			if got.data.text != v.data["a.py"] {
				t.Fatalf("%s read %q", name, got.data.text)
			}
		}
		return err
	}
	for name := range readers {
		if err := load(name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if p.calls.Load() != 1 {
			t.Fatalf("%s parsed the same bytes again", name)
		}
	}
	readers["agent"].data["a.py"] = "two"
	if err := load("agent"); err != nil || p.calls.Load() != 2 {
		t.Fatalf("changed bytes were not parsed: %v", err)
	}
	if err := load("person"); err != nil || p.calls.Load() != 2 {
		t.Fatalf("one reader's change cost another its parse: %v", err)
	}
	readers["person"].revoked.Store(true)
	before := c.Stats()
	if err := load("person"); !errors.Is(err, ErrRevoked) {
		t.Fatalf("a hit was served without permission: %v", err)
	}
	if c.Stats() != before {
		t.Fatal("a refused reader touched the cache")
	}
}

// What one reader works with, or what the cache keeps, never refuses another.
func TestReadersDoNotShareWorkingMemory(t *testing.T) {
	c := NewCacheWithBudget(nil)
	for _, root := range []string{"a", "b", "c", "d", "e"} {
		release, err := c.reserveTransient(t.Context(), root, MaxRootBytes, nil)
		if err != nil {
			t.Fatalf("%s refused by the others: %v", root, err)
		}
		t.Cleanup(release)
		if _, err := c.reserveTransient(t.Context(), root, 1, nil); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s exceeded its own bound: %v", root, err)
		}
	}
}

func TestConcurrentParseHasIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCacheWithBudget(nil)
		p := &countedParser{gate: make(chan struct{})}
		v := fixture(map[string]string{"a.py": "one"})
		files, _ := v.Files(t.Context(), ReadsPath)
		k := key{p.Version(), files[0]}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var first, second error
		go func() { _, first = c.get(ctx, k, p, v, c.memory.external) }()
		synctest.Wait()
		go func() {
			var got *entry
			got, second = c.get(t.Context(), k, p, v, c.memory.external)
			if got != nil {
				c.unpin(got)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(p.gate)
		synctest.Wait()
		if !errors.Is(first, context.Canceled) || second != nil || p.calls.Load() != 1 || c.Stats().Joined != 1 {
			t.Fatalf("bad coalescing %v %v %+v", first, second, c.Stats())
		}
	})
}

func TestChangedBytesWithoutInventoryAdvanceAbort(t *testing.T) {
	v := fixture(map[string]string{"a.py": "one"})
	files, _ := v.Files(t.Context(), ReadsPath)
	v.data["a.py"] = "two"
	p := &countedParser{}
	_, err := NewCacheWithBudget(nil).get(t.Context(), key{file: files[0]}, p, v, nil)
	if !errors.Is(err, ErrRevoked) || p.calls.Load() != 0 {
		t.Fatalf("parsed stale bytes: %v", err)
	}
}

type heldRead struct {
	*lease
	gate chan struct{}
}

func (v *heldRead) Read(ctx context.Context, f File) ([]byte, error) {
	if v.gate != nil {
		<-v.gate
	}
	return v.lease.Read(ctx, f)
}

type heldBudget struct {
	gate         chan struct{}
	calls, bytes atomic.Int64
}

func (b *heldBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if b.calls.Add(1) == 2 && b.gate != nil {
		<-b.gate
	}
	b.bytes.Add(n)
	return func() { b.bytes.Add(-n) }, nil
}

func TestRevocationBeforeAndAfterParseDoesNotRepopulate(t *testing.T) {
	for _, phase := range []string{"read", "parse", "publish"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				v := &heldRead{lease: fixture(map[string]string{"a.py": "src"})}
				p := &countedParser{}
				b := &heldBudget{}
				switch phase {
				case "read":
					v.gate = gate
				case "parse":
					p.gate = gate
				case "publish":
					b.gate = gate
				}
				c := NewCacheWithBudget(b)
				files, _ := v.Files(t.Context(), ReadsPath)
				k := key{p.Version(), files[0]}
				var got *entry
				var err error
				go func() { got, err = c.get(t.Context(), k, p, v, c.memory.external) }()
				synctest.Wait()
				_ = c.Close()
				close(gate)
				synctest.Wait()
				if got != nil || !errors.Is(err, ErrRevoked) {
					t.Fatalf("revoked read delivered: %v %v", got, err)
				}
				if _, err = c.get(t.Context(), k, p, v, c.memory.external); !errors.Is(err, ErrRevoked) || b.bytes.Load() != 0 || c.Stats().Bytes != 0 {
					t.Fatalf("reopened or leaked: %v %+v", err, c.Stats())
				}
			})
		})
	}
}

func TestPinnedUnitChargeOutlivesEviction(t *testing.T) {
	b := &heldBudget{}
	c := NewCacheWithBudget(b)
	p := &countedParser{}
	v := fixture(map[string]string{"a.py": "src"})
	files, _ := v.Files(t.Context(), ReadsPath)
	k := key{p.Version(), files[0]}
	e, err := c.get(t.Context(), k, p, v, c.memory.external)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	v.revoked.Store(true)
	if got, err := c.get(t.Context(), k, p, v, c.memory.external); got != nil || !errors.Is(err, ErrRevoked) {
		t.Fatalf("cache ignored lease: %v", err)
	}
	_ = c.Close()
	if b.bytes.Load() != e.data.bytes() {
		t.Fatalf("pinned charge %d want %d", b.bytes.Load(), e.data.bytes())
	}
	c.unpin(e)
	if b.bytes.Load() != 0 || c.Stats().Bytes != 0 {
		t.Fatalf("leaked charge %+v", c.Stats())
	}
}

func TestSourceBudgetEndsBeforeSharedSyntax(t *testing.T) {
	retained := &heldBudget{}
	cache := NewCacheWithBudget(retained)
	v := fixture(map[string]string{"a.py": "pass"})
	p := &countedParser{}
	for i := 0; i < 2; i++ {
		transient := &heldBudget{}
		src := NewSourceWithBudget(cache, v, p, transient)
		if _, err := src.Load(t.Context(), []string{"calls"}); err != nil {
			t.Fatalf("load: %v", err)
		}
		if transient.bytes.Load() <= 0 || retained.bytes.Load() <= 0 || cache.Stats().Bytes != retained.bytes.Load()+transient.bytes.Load() {
			t.Fatal("incorrect shared accounting")
		}
		src.Close()
		if transient.bytes.Load() != 0 || retained.bytes.Load() == 0 || cache.Stats().Bytes != retained.bytes.Load() {
			t.Fatal("invocation leaked into session")
		}
	}
	_ = cache.Close()
	if p.calls.Load() != 1 || retained.bytes.Load() != 0 || cache.Stats().Bytes != 0 {
		t.Fatalf("wrong cache lifetime: %+v", cache.Stats())
	}
}

func TestCloseRetiresEveryRootAndChargesOutstandingPins(t *testing.T) {
	retained := &heldBudget{}
	c := NewCacheWithBudget(retained)
	p := &countedParser{}
	var leases []*Source
	for _, root := range []string{"a", "b"} {
		v := fixture(map[string]string{root + ".py": "pass"})
		v.id.RootID = root
		src := NewSourceWithBudget(c, v, p, &heldBudget{})
		if _, err := src.Load(t.Context(), []string{"calls"}); err != nil {
			t.Fatalf("load: %v", err)
		}
		leases = append(leases, src)
	}
	c.Close()
	c.Close()
	if retained.bytes.Load() == 0 || c.Stats().Evicted != 2 {
		t.Fatal("released active pins or failed to drop resident entries")
	}
	leases = append(leases, NewSourceWithBudget(c, fixture(nil), p, c.memory.external))
	for _, src := range leases {
		if _, err := src.Load(t.Context(), []string{"snapshot"}); !errors.Is(err, ErrRevoked) {
			t.Fatalf("accepted closed cache: %v", err)
		}
		src.Close()
	}
	if retained.bytes.Load() != 0 || c.Stats().Bytes != 0 {
		t.Fatal("closed cache retained charges")
	}
}

func TestFinalWaiterReturnsOnlyAfterCancellationCleanup(t *testing.T) {
	for _, count := range []int{1, 65} {
		for _, tail := range []bool{false, true} {
			t.Run(fmt.Sprintf("files=%d/noninterruptible=%t", count, tail), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					host := &heldBudget{}
					c := NewCacheWithBudget(host)
					defer c.Close()
					p := &countedParser{gate: make(chan struct{}), noninterruptible: tail}
					files := make(map[string]string, count)
					for i := range count {
						files[fmt.Sprintf("mod%d.py", i)] = "pass"
					}
					v := fixture(files)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					finished := make(chan error, 1)
					go func() {
						s := NewSourceWithBudget(c, v, p, host)
						_, err := s.Load(ctx, []string{"calls"})
						s.Close()
						finished <- err
					}()
					synctest.Wait()
					admitted := int64(min(count, MaxWorkers))
					charged := host.bytes.Load()
					if p.calls.Load() != admitted || v.reads.Load() != admitted || charged <= 0 || c.Stats().Bytes != charged {
						t.Errorf("blocked work: reads=%d parses=%d charged=%d stats=%+v", v.reads.Load(), p.calls.Load(), charged, c.Stats())
					}
					cancel()
					synctest.Wait()
					if tail {
						if len(finished) != 0 || host.bytes.Load() != charged || c.Stats().Bytes != charged {
							t.Errorf("released outstanding parser work: before=%d after=%d stats=%+v", charged, host.bytes.Load(), c.Stats())
						}
					} else if len(finished) != 1 || host.bytes.Load() != 0 || c.Stats().Bytes != 0 {
						t.Errorf("interruptible work did not drain before gate release: charged=%d stats=%+v", host.bytes.Load(), c.Stats())
					}
					if p.calls.Load() != admitted || v.reads.Load() != admitted {
						t.Errorf("cancellation admitted more work: reads=%d parses=%d", v.reads.Load(), p.calls.Load())
					}
					close(p.gate)
					if err := <-finished; !errors.Is(err, context.Canceled) {
						t.Fatalf("cancellation: %v", err)
					}
					stats := c.Stats()
					if p.calls.Load() != admitted || v.reads.Load() != admitted || host.bytes.Load() != 0 || stats.Bytes != 0 || stats.HighWater < charged || stats.HighWater > MaxRootBytes {
						t.Fatalf("work after cancellation: reads=%d parses=%d charged=%d stats=%+v", v.reads.Load(), p.calls.Load(), host.bytes.Load(), stats)
					}
				})
			})
		}
	}
}

// Failed parses are charged only while they run. However many fail, each
// file is attempted once per source and reported with its own failure; no
// file is left out for a project-wide total.
func TestFailedParsesLeaveLaterFilesToTheBudget(t *testing.T) {
	const failed = 64
	files := map[string]string{
		"a.py":      strings.Repeat(" ", MaxFileBytes+1),
		"z_good.py": "def ok():\n    return 1\n",
	}
	for i := range failed {
		files[fmt.Sprintf("bad%02d.py", i)] = "!"
	}
	budget := &heldBudget{}
	cache := NewCacheWithBudget(budget)
	p := &refusedUnlessGoodParser{}
	src := NewSourceWithBudget(cache, fixture(files), p, cache.memory.external)
	for range 2 {
		snap, err := src.Load(t.Context(), []string{"calls"})
		if err != nil {
			t.Fatalf("partial scan: %v", err)
		}
		gaps := map[any]int{}
		for _, row := range snap.Tables["diagnostics"] {
			if row[2] == "calls" {
				gaps[row[0]]++
			}
		}
		if len(gaps) != 2 || gaps["oversized"] != 1 || gaps["parse_error"] != failed || p.calls.Load() != failed+1 {
			t.Fatalf("attempts=%d gaps=%v", p.calls.Load(), gaps)
		}
		if budget.bytes.Load() == 0 {
			t.Fatal("good file z_good.py was not retained in cache budget")
		}
	}
	src.Close()
	cache.Close()
	if budget.bytes.Load() != 0 {
		t.Fatalf("retained after refusal: %d", budget.bytes.Load())
	}
}

type refusedUnlessGoodParser struct {
	calls atomic.Int64
}

func (*refusedUnlessGoodParser) Version() string { return "failed-with-good" }

func (p *refusedUnlessGoodParser) Parse(_ context.Context, f File, b []byte) (Syntax, error) {
	p.calls.Add(1)
	if f.Path == "z_good.py" {
		return Syntax{Nodes: []Node{{Kind: "module", Line: 1, Column: 1, End: len(b), Parent: -1}}}, nil
	}
	return Syntax{}, ErrSyntax
}

type retiringParser struct {
	countedParser
	caller  context.Context
	failure error
}

func (p *retiringParser) Parse(ctx context.Context, f File, b []byte) (Syntax, error) {
	if p.calls.Load() == 0 {
		p.calls.Add(1)
		<-p.caller.Done()
		return Syntax{}, p.failure
	}
	return p.countedParser.Parse(ctx, f, b)
}

func TestCanceledParseCallerReacquiresOnlyForValidatedSurvivor(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failure, want error
		secondReads   int64
	}{
		{"canceled", context.Canceled, nil, 1},
		{"expired", context.DeadlineExceeded, nil, 1},
		{"revoked", context.Canceled, ErrRevoked, 0},
		{"replacement", context.Canceled, ErrRevoked, 0},
		{"changed", context.Canceled, ErrRevoked, 1},
		{"malformed", ErrSyntax, errParse, 0},
		{"pressure", ErrLimit, ErrLimit, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := NewCacheWithBudget(nil)
				defer c.Close()
				leader := fixture(map[string]string{"a.py": "one"})
				peer := fixture(map[string]string{"a.py": "one"})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := &retiringParser{caller: ctx, failure: tc.failure}
				files, _ := leader.Files(t.Context(), ReadsPath)
				k := key{p.Version(), files[0]}
				var first, second error
				go func() { _, first = c.get(ctx, k, p, leader, nil) }()
				synctest.Wait()
				go func() {
					var item *entry
					item, second = c.get(t.Context(), k, p, peer, nil)
					if item != nil {
						c.unpin(item)
					}
				}()
				synctest.Wait()
				switch tc.name {
				case "revoked":
					peer.revoked.Store(true)
				case "replacement":
					peer.id.SnapshotID = "different"
				case "changed":
					peer.data["a.py"] = "two"
				}
				cancel()
				synctest.Wait()
				if !errors.Is(first, context.Canceled) || !errors.Is(second, tc.want) || peer.reads.Load() != tc.secondReads || c.Stats().Joined != 1 {
					t.Fatalf("leader=%v peer=%v reads=%d stats=%+v", first, second, peer.reads.Load(), c.Stats())
				}
				wantParses := int64(1)
				if tc.want == nil {
					wantParses++
				}
				if p.calls.Load() != wantParses {
					t.Fatalf("parse count %d", p.calls.Load())
				}
				if err := c.Close(); err != nil || c.Stats().Bytes != 0 {
					t.Fatalf("retained worker reservations: %v %+v", err, c.Stats())
				}
			})
		})
	}
}
