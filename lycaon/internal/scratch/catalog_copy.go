package scratch

import "github.com/lycaon/lycaon/internal/descriptors"

// CatalogCopy is a peak of destination arena and other temporary bytes.
// Existing free pages in the destination arena cover only its payload.
type CatalogCopy struct {
	Extent         *Extent
	Payload, Total int64
}

func (r *CatalogReservation) copyClaimsLocked(copy CatalogCopy) (*backingFile, int64) {
	if copy.Extent == nil {
		return nil, 0
	}
	f := privateBacking.files[copy.Extent.domain]
	if f == nil {
		return nil, 0
	}
	free := int64(len(f.free)) - f.claimed
	if f == r.file {
		free += r.claims
	}
	return f, min(free, copy.Payload/backingPageBytes)
}

func (r *CatalogReservation) FitsCopy(copy CatalogCopy, limit int64) bool {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	_, claims := r.copyClaimsLocked(copy)
	return copy.Total-claims*backingPageBytes-r.bytes <= limit-s.catalogBytes-s.reserved
}

func (r *CatalogReservation) releaseClaimsLocked(s *backingStore) {
	if r.file != nil {
		f := r.file
		f.claimed -= r.claims
		r.file, r.claims = nil, 0
		// Consumed claims may have left only the remaining logical extents.
		if s.files[f.domain] == f {
			_ = s.releaseLocked(f, nil, false)
		}
	}
}

func (r *CatalogReservation) ReserveCopy(copy CatalogCopy, limit int64) error {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	f, claims := r.copyClaimsLocked(copy)
	cost := copy.Total - claims*backingPageBytes
	delta := cost - r.bytes
	if delta > limit-s.catalogBytes-s.reserved {
		descriptors.Process().NoteCatalogSpaceDenied()
		return ErrCatalogCapacity
	}
	if f != r.file {
		r.releaseClaimsLocked(s)
	}
	if f != nil {
		f.claimed += claims - r.claims
	}
	r.file, r.claims = f, claims
	s.reserved += delta
	r.bytes = cost
	s.observeLocked(limit)
	return nil
}

// RestoreCopy transfers funds that remained reserved throughout the copy and
// cancellation. It does not compete with unrelated roots to reacquire space.
func (r *CatalogReservation) RestoreCopy(loan *CatalogReservation) {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	r.bytes += loan.bytes
	loan.bytes = 0
	if loan.claims > 0 {
		r.file = loan.file
		r.claims += loan.claims
	}
	loan.file, loan.claims, loan.loan = nil, 0, false
}
