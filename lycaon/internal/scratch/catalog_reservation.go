package scratch

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/descriptors"
)

var ErrCatalogCapacity = fmt.Errorf("catalog working capacity unavailable: %w", descriptors.ErrCapacity)

// CatalogReservation holds space for a resource outside the raw backing file,
// such as a SQLite temporary database. Its owner caps the resource to the
// reserved size before allowing any I/O that could extend it.
type CatalogReservation struct {
	bytes  int64 // protected by privateBacking.mu
	file   *backingFile
	claims int64

	// A compaction loan keeps the active head's dedicated payload and workspace
	// credits distinct. Candidate allocations refund their lender before unlock.
	loan        bool
	payloadCash int64
	lender      *CatalogReservation
	borrowed    int64
}

func (r *CatalogReservation) Resize(size, limit int64) error {
	return r.ResizeFrom(size, limit, nil)
}

// ResizeFrom transfers held capacity to a workspace without an unreserved
// interval between releasing copy escrow and acquiring physical space.
func (r *CatalogReservation) ResizeFrom(size, limit int64, source *CatalogReservation) error {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	delta := size - r.bytes
	transfer := source.available(delta)
	if source != nil && source.loan {
		transfer = min(transfer, source.bytes-source.payloadCash)
	}
	if size < 0 || delta > 0 && delta-transfer > limit-s.catalogBytes-s.reserved {
		descriptors.Process().NoteCatalogSpaceDenied()
		return ErrCatalogCapacity
	}
	if source != nil {
		source.bytes -= transfer
		if transfer > 0 && source.loan {
			r.lender = source
			r.borrowed += transfer
		}
	}
	if delta < 0 {
		transfer -= r.refundLocked(-delta)
	}
	s.reserved += delta - transfer
	r.bytes = size
	if delta != 0 {
		s.observeLocked(limit)
	}
	return nil
}

func (r *CatalogReservation) Close() {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= r.bytes - r.refundLocked(r.bytes)
	r.loan = false
	r.bytes = 0
	r.releaseClaimsLocked(s)
	s.observeLocked(0)
}

type CatalogUsage struct {
	Allocated, Reserved, Reusable int64
	BackingFiles                  int
}

func CatalogWorkingSet() CatalogUsage {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageLocked()
}
func (s *backingStore) usageLocked() CatalogUsage {
	u := CatalogUsage{Allocated: s.catalogBytes, Reserved: s.reserved}
	for _, f := range s.files {
		if !f.domain.spool {
			u.BackingFiles++
			u.Reusable += int64(len(f.free)) * backingPageBytes
		}
	}
	return u
}

func (r *CatalogReservation) available(n int64) int64 {
	if r == nil {
		return 0
	}
	return min(r.bytes, max(0, n))
}

func (r *CatalogReservation) refundLocked(released int64) int64 {
	amount := min(r.borrowed, released)
	r.borrowed -= amount
	if r.lender == nil || !r.lender.loan {
		return 0
	}
	r.lender.bytes += amount
	return amount
}

func (r *CatalogReservation) TakeCopy(copy CatalogCopy) *CatalogReservation {
	privateBacking.mu.Lock()
	defer privateBacking.mu.Unlock()
	payload := max(0, (copy.Payload/backingPageBytes-r.claims)*backingPageBytes)
	out := &CatalogReservation{bytes: r.bytes, file: r.file, claims: r.claims, loan: true, payloadCash: min(payload, r.bytes)}
	r.bytes, r.file, r.claims = 0, nil, 0
	return out
}

const CatalogPageBytes = backingPageBytes

func (r *CatalogReservation) CanResize(size, limit int64) bool {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	return size <= r.bytes || size-r.bytes <= limit-s.catalogBytes-s.reserved
}

func (s *backingStore) observeLocked(limit int64) {
	if s != &privateBacking {
		return
	}
	if limit > 0 {
		s.ceiling = limit
	}
	u := s.usageLocked()
	descriptors.Process().ObserveCatalogBytes(u.Allocated, u.Reserved, u.Reusable, s.ceiling)
}
