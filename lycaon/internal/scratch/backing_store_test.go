package scratch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBoundedExtentReclaimsSpaceWithoutInvalidatingOtherReaders(t *testing.T) {
	s := backingStore{files: make(map[backingDomain]*backingFile)}
	dir := t.TempDir()
	open := func() *Extent {
		t.Helper()
		e, err := s.open(dir, false, 2*backingPageBytes)
		testutil.FailErr(t, "open test extent", err)
		t.Cleanup(func() { _ = e.Close() })
		return e
	}
	a, b, c := open(), open(), open()
	if len(s.files) != 1 {
		t.Fatal("domains did not share one physical file")
	}
	_, err := a.Write(bytes.Repeat([]byte{1}, backingPageBytes))
	testutil.FailErr(t, "fill first page", err)
	_, err = b.Write([]byte{2})
	testutil.FailErr(t, "append second page", err)
	if n, err := c.Write([]byte{3}); n != 0 || !errors.Is(err, descriptors.ErrCapacity) {
		t.Fatalf("over-budget write returned %d, %v", n, err)
	}
	testutil.FailErr(t, "close first extent", a.Close())
	_, err = c.Write([]byte{3})
	testutil.FailErr(t, "reuse freed page", err)
	buf := make([]byte, 1)
	if _, err = a.ReadAt(buf, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatal("closed extent could read reused page")
	}
	_, err = b.ReadAt(buf, 0)
	testutil.FailErr(t, "read independent extent", err)
	if buf[0] != 2 || s.catalogBytes != 2*backingPageBytes {
		t.Fatal("independent extent overwritten or accounting changed")
	}
	testutil.FailErr(t, "return tail", b.Close())
	if s.catalogBytes != backingPageBytes {
		t.Fatal("free tail was not truncated")
	}
	testutil.FailErr(t, "return last page", c.Close())
	if s.catalogBytes != 0 || len(s.files) != 0 {
		t.Fatal("empty arena retained")
	}
}

func TestSpoolCloseRevokesSnapshotAcrossReuse(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	first, err := NewByteSpool()
	testutil.FailErr(t, "open first spool", err)
	second, err := NewByteSpool()
	testutil.FailErr(t, "open second spool", err)
	defer second.Close()
	_, err = first.Write([]byte("first-canary"))
	testutil.FailErr(t, "write first spool", err)
	r, err := first.Reader()
	testutil.FailErr(t, "open snapshot", err)
	testutil.FailErr(t, "revoke first spool", first.Close())
	_, err = second.Write([]byte("other-canary"))
	testutil.FailErr(t, "write second spool", err)
	buf := make([]byte, 5)
	if n, err := r.ReadAt(buf, 0); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("revoked reader returned %d bytes and %v", n, err)
	}
}

func TestWorkspaceReservationAndCatalogPagesShareCeiling(t *testing.T) {
	initial := CatalogWorkingSet()
	limit := initial.Allocated + initial.Reserved + 2*backingPageBytes
	var remap CatalogReservation
	t.Cleanup(remap.Close)
	testutil.FailErr(t, "reserve remap pages", remap.Resize(backingPageBytes, limit))
	e, err := NewCatalogExtent(t.TempDir(), limit)
	testutil.FailErr(t, "create logical catalog", err)
	t.Cleanup(func() { _ = e.Close() })
	_, err = e.Write(make([]byte, backingPageBytes))
	testutil.FailErr(t, "allocate source page", err)
	if err := remap.Resize(2*backingPageBytes, limit); !errors.Is(err, descriptors.ErrCapacity) {
		t.Fatalf("workspace growth: %v", err)
	}
	if _, err := e.Write([]byte{1}); !errors.Is(err, descriptors.ErrCapacity) {
		t.Fatalf("arena growth: %v", err)
	}
	remap.Close()
	_, err = e.Write([]byte{1})
	testutil.FailErr(t, "use released workspace capacity", err)
}

func TestCopyEscrowClaimsReusableArenaPages(t *testing.T) {
	dir := t.TempDir()
	base := CatalogWorkingSet()
	limit := base.Allocated + base.Reserved + 2*CatalogPageBytes
	open := func() *Extent {
		e, err := NewCatalogExtent(dir, limit)
		testutil.FailErr(t, "open extent", err)
		t.Cleanup(func() { _ = e.Close() })
		return e
	}
	old, source := open(), open()
	_, err := old.Write([]byte{1})
	testutil.FailErr(t, "create interior page", err)
	_, err = source.Write([]byte{2})
	testutil.FailErr(t, "hold later page", err)
	testutil.FailErr(t, "release hole", old.Close())
	var escrow CatalogReservation
	t.Cleanup(escrow.Close)
	plan := CatalogCopy{Extent: source, Payload: CatalogPageBytes, Total: CatalogPageBytes}
	testutil.FailErr(t, "reserve copy within existing high-water", escrow.ReserveCopy(plan, limit))
	intruder := open()
	if _, err = intruder.Write([]byte{3}); !errors.Is(err, ErrCatalogCapacity) {
		t.Fatalf("ordinary writer consumed escrow: %v", err)
	}
	dest, err := escrow.NewExtent(dir, limit)
	testutil.FailErr(t, "open destination", err)
	defer dest.Close()
	_, err = dest.Write([]byte{4})
	testutil.FailErr(t, "use reserved hole", err)
	buf := make([]byte, 1)
	_, err = source.ReadAt(buf, 0)
	testutil.FailErr(t, "read unrelated source", err)
	if buf[0] != 2 || CatalogWorkingSet().Allocated != limit-base.Reserved {
		t.Fatal("source or high water changed")
	}
}

type failedArenaWrite struct {
	arenaIO
	fail error
}

func (f failedArenaWrite) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.arenaIO.WriteAt(p[:1], off)
	if err != nil {
		return n, err
	}
	return n, f.fail
}

func TestFailedArenaAppendReturnsAllProvisionalPages(t *testing.T) {
	for _, failure := range []error{nil, syscall.ENOSPC, syscall.EIO} {
		e, err := NewCatalogExtent(t.TempDir(), 4*CatalogPageBytes)
		testutil.FailErr(t, "open extent", err)
		_, err = e.Write([]byte("previous"))
		testutil.FailErr(t, "commit first record", err)
		base := CatalogWorkingSet()
		f := e.backing
		native := f.file
		f.file = failedArenaWrite{arenaIO: native, fail: failure}
		_, err = e.Write(make([]byte, 2*CatalogPageBytes))
		want := failure
		if want == nil {
			want = io.ErrShortWrite
		}
		if !errors.Is(err, want) || e.Size() != 8 || CatalogWorkingSet() != base {
			t.Fatalf("failed append left changed state: size=%d err=%v usage=%+v", e.Size(), err, CatalogWorkingSet())
		}
		f.file = native
		_, err = e.Write([]byte("-next"))
		testutil.FailErr(t, "retry aborted append", err)
		b := make([]byte, 13)
		_, err = e.ReadAt(b, 0)
		testutil.FailErr(t, "read committed payload", err)
		if string(b) != "previous-next" {
			t.Fatalf("unexpected payload %q", b)
		}
		testutil.FailErr(t, "close extent", e.Close())
	}
}

func TestNinthBackingDomainWaitsForOnePhysicalClose(t *testing.T) {
	base := CatalogWorkingSet()
	var held []*Extent
	defer func() {
		for _, e := range held {
			_ = e.Close()
		}
	}()
	for range 8 {
		e, err := NewCatalogExtent(t.TempDir(), 1<<20)
		testutil.FailErr(t, "admit backing domain", err)
		held = append(held, e)
	}
	dir := t.TempDir()
	if _, err := NewCatalogExtent(dir, 1<<20); !errors.Is(err, descriptors.ErrCapacity) {
		t.Fatalf("ninth domain: %v", err)
	}
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect denied domain", err)
	if len(files) != 0 || CatalogWorkingSet().BackingFiles != base.BackingFiles+8 {
		t.Fatal("denial changed backing ownership")
	}
	testutil.FailErr(t, "release one domain", held[0].Close())
	e, err := NewCatalogExtent(dir, 1<<20)
	testutil.FailErr(t, "replace released domain", err)
	held = append(held, e)
}

type cancelingArenaWrite struct {
	arenaIO
	cancel context.CancelFunc
}

func (f cancelingArenaWrite) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.arenaIO.WriteAt(p, off)
	f.cancel()
	return n, err
}

func TestCanceledMultiPageAppendCannotPublishItsPrefix(t *testing.T) {
	e, err := NewCatalogExtent(t.TempDir(), 4*CatalogPageBytes)
	testutil.FailErr(t, "create cancel fixture", err)
	defer e.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := e.backing
	f.file = cancelingArenaWrite{arenaIO: f.file, cancel: cancel}
	before := CatalogWorkingSet()
	_, err = e.WriteContext(ctx, make([]byte, 3*CatalogPageBytes))
	if !errors.Is(err, context.Canceled) || e.Size() != 0 || CatalogWorkingSet() != before {
		t.Fatalf("canceled prefix visible: %v, %+v", err, CatalogWorkingSet())
	}
}
