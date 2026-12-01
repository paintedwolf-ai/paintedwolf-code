package scratch

import "github.com/lycaon/lycaon/internal/descriptors"

// CatalogReservation holds space for a resource outside the raw backing file,
// such as a SQLite temporary database. Its owner caps the resource to the
// reserved size before allowing any I/O that could extend it.
type CatalogReservation struct {
	bytes int64 // protected by privateBacking.mu
}

func (r *CatalogReservation) Resize(size, limit int64) error {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	delta := size - r.bytes
	if size < 0 || delta > 0 && delta > limit-s.catalogBytes-s.reserved {
		return descriptors.ErrCapacity
	}
	s.reserved += delta
	r.bytes = size
	return nil
}

func (r *CatalogReservation) Close() { _ = r.Resize(0, 0) }

type CatalogUsage struct {
	Allocated, Reserved, Reusable int64
	BackingFiles                  int
}

func CatalogWorkingSet() CatalogUsage {
	s := &privateBacking
	s.mu.Lock()
	defer s.mu.Unlock()
	u := CatalogUsage{Allocated: s.catalogBytes, Reserved: s.reserved}
	for _, f := range s.files {
		if !f.domain.spool {
			u.BackingFiles++
			u.Reusable += int64(len(f.free)) * backingPageBytes
		}
	}
	return u
}
