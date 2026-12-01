package scratch

import (
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// Each page is owned by exactly one logical extent until its last I/O completes.
const backingPageBytes = 64 << 10

type backingDomain struct {
	directory string
	spool     bool
}
type arenaIO interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Truncate(int64) error
}

type backingFile struct {
	domain  backingDomain
	file    arenaIO
	lease   *descriptors.Lease
	refs    int
	pages   int64
	claimed int64
	free    map[int64]struct{}
}

type backingStore struct {
	mu           sync.Mutex
	files        map[backingDomain]*backingFile
	catalogBytes int64
	reserved     int64
	ceiling      int64
}

var privateBacking = backingStore{files: make(map[backingDomain]*backingFile)}

// NewCatalogExtent opens a logical segment in the cache directory's shared arena.
func NewCatalogExtent(dir string, byteLimit int64) (*Extent, error) {
	if byteLimit <= 0 {
		return nil, os.ErrInvalid
	}
	return privateBacking.open(dir, false, byteLimit)
}

// NewExtent spends held copy escrow when the arena actually grows.
func (r *CatalogReservation) NewExtent(dir string, limit int64) (*Extent, error) {
	e, err := NewCatalogExtent(dir, limit)
	if err == nil {
		e.escrow = r
	}
	return e, err
}

func (s *backingStore) open(dir string, spool bool, limit int64) (*Extent, error) {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return nil, err
	}
	domain := backingDomain{directory: canonical, spool: spool}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[domain]
	if f == nil {
		lease, ok := descriptors.Process().TryAcquire(descriptors.Backing, 1)
		if !ok {
			return nil, descriptors.ErrCapacity
		}
		file, err := OpenAnonymous(canonical, "pw-backing-*.tmp")
		if err != nil {
			lease.Release()
			descriptors.Process().NoteError(err)
			return nil, err
		}
		lease.Attach(file.Fd())
		f = &backingFile{domain: domain, file: file, lease: lease, free: make(map[int64]struct{})}
		s.files[domain] = f
	}
	f.refs++
	return &Extent{store: s, backing: f, domain: domain, limit: limit}, nil
}

func (s *backingStore) reserve(f *backingFile, n int64, limit int64, escrow *CatalogReservation) ([]int64, int64, error) {
	if n == 0 {
		return nil, 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var claims int64
	if escrow != nil && escrow.file == f {
		claims = min(n, escrow.claims)
	}
	reuse := min(n, int64(len(f.free))-f.claimed+claims)
	growth := n - reuse
	cost := growth * backingPageBytes
	transfer := escrow.available(cost)
	if escrow != nil && escrow.loan {
		transfer = min(transfer, escrow.payloadCash)
	}
	if !f.domain.spool && cost-transfer > limit-s.catalogBytes-s.reserved {
		if s == &privateBacking {
			descriptors.Process().NoteCatalogSpaceDenied()
		}
		return nil, 0, ErrCatalogCapacity
	}
	if claims > 0 {
		escrow.claims -= claims
		f.claimed -= claims
	}
	pages := make([]int64, 0, n)
	for id := range f.free {
		if int64(len(pages)) == reuse {
			break
		}
		pages = append(pages, id)
		delete(f.free, id)
		if int64(len(pages)) == n {
			break
		}
	}
	for int64(len(pages)) < n {
		pages = append(pages, f.pages)
		f.pages++
	}
	if !f.domain.spool {
		s.catalogBytes += cost
		if escrow != nil {
			escrow.bytes -= transfer
			if escrow.loan {
				escrow.payloadCash -= transfer
			}
			s.reserved -= transfer
		}
		s.observeLocked(limit)
	}
	return pages, claims + transfer/backingPageBytes, nil
}

func (s *backingStore) release(f *backingFile, pages []int64, closing bool, escrow *CatalogReservation, charged int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if escrow != nil && escrow.loan && charged > 0 {
		// Claim the candidate pages before they become reusable or truncatable.
		escrow.file = f
		escrow.claims += charged
		f.claimed += charged
	}
	return s.releaseLocked(f, pages, closing)
}
func (s *backingStore) releaseLocked(f *backingFile, pages []int64, closing bool) error {
	if !f.domain.spool {
		defer s.observeLocked(0)
	}
	for _, page := range pages {
		f.free[page] = struct{}{}
	}
	if closing {
		f.refs--
	}
	if f.refs == 0 && f.claimed == 0 {
		delete(s.files, f.domain)
		if !f.domain.spool {
			s.catalogBytes -= f.pages * backingPageBytes
		}
		f.lease.BeforeClose()
		err := f.file.Close()
		f.lease.Release()
		return err
	}
	tail := f.pages
	for tail > 0 && f.pages-tail < int64(len(f.free))-f.claimed {
		if _, ok := f.free[tail-1]; !ok {
			break
		}
		tail--
	}
	if tail == f.pages {
		return nil
	}
	if err := f.file.Truncate(tail * backingPageBytes); err != nil {
		return err
	}
	for id := tail; id < f.pages; id++ {
		delete(f.free, id)
	}
	if !f.domain.spool {
		s.catalogBytes -= (f.pages - tail) * backingPageBytes
	}
	f.pages = tail
	return nil
}

// CatalogBackingBytes includes allocated high-water gaps awaiting reuse or truncation.
func CatalogBackingBytes() int64 {
	privateBacking.mu.Lock()
	defer privateBacking.mu.Unlock()
	return privateBacking.catalogBytes
}
