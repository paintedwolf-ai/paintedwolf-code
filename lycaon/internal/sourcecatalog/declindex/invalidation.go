package declindex

import (
	"context"
	"io/fs"
	"slices"
)

func (s *Store) markDirty(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidationSeq++
	s.coverage = nil
	seq := s.invalidationSeq
	if len(paths) == 0 {
		s.dirtyAllSeq = seq
		return
	}
	if s.dirtyPathSeq == nil {
		s.dirtyPathSeq = make(map[string]uint64, len(paths))
	}
	for _, p := range paths {
		if p != "." && fs.ValidPath(p) {
			s.dirtyPathSeq[p] = seq
		} else {
			// Root-level invalidation (e.g. ".") dirties the whole root.
			s.dirtyAllSeq = seq
		}
	}
}

type dirtySnapshot struct {
	seq             uint64
	allSeq          uint64
	pathSeq         map[string]uint64
	verifiedPathSeq map[string]uint64
}

func (d dirtySnapshot) requiredSeq(rel string) uint64 {
	req := d.allSeq
	if ps := d.pathSeq[rel]; ps > req {
		req = ps
	}
	return req
}

func (d dirtySnapshot) verifiedSeq(rel string) uint64 {
	return d.verifiedPathSeq[rel]
}

func (s *Store) currentInvalidationSeq() uint64 {
	s.mu.Lock()
	seq := s.invalidationSeq
	s.mu.Unlock()
	return seq
}

// snapshotDirty reads the current invalidation state WITHOUT consuming it.
// Consumption happens only after a successful commit for the verified paths/scope.
func (s *Store) snapshotDirty() dirtySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var copyMap map[string]uint64
	if len(s.dirtyPathSeq) > 0 {
		copyMap = make(map[string]uint64, len(s.dirtyPathSeq))
		for k, v := range s.dirtyPathSeq {
			copyMap[k] = v
		}
	}
	var copyVerified map[string]uint64
	if len(s.verifiedPathSeq) > 0 {
		copyVerified = make(map[string]uint64, len(s.verifiedPathSeq))
		for k, v := range s.verifiedPathSeq {
			copyVerified[k] = v
		}
	}
	return dirtySnapshot{
		seq:             s.invalidationSeq,
		allSeq:          s.dirtyAllSeq,
		pathSeq:         copyMap,
		verifiedPathSeq: copyVerified,
	}
}

func (s *Store) snapshotVerifiedPaths(paths []string) map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.verifiedPathSeq) == 0 || len(paths) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(paths))
	for _, p := range paths {
		if v, ok := s.verifiedPathSeq[p]; ok {
			out[p] = v
		}
	}
	return out
}

// markPathsCleaned records this process's verified sequence for published paths
// and prunes dirtyPathSeq entries satisfied by verifiedSeq.
func (s *Store) markPathsCleaned(paths []string, verifiedSeq uint64) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verifiedPathSeq == nil {
		s.verifiedPathSeq = make(map[string]uint64, len(paths))
	}
	for _, p := range paths {
		if verifiedSeq > s.verifiedPathSeq[p] {
			s.verifiedPathSeq[p] = verifiedSeq
		}
		if cur, ok := s.dirtyPathSeq[p]; ok && cur <= verifiedSeq {
			delete(s.dirtyPathSeq, p)
		}
	}
}

// markPathsDeleted drops verifiedPathSeq entries for deleted files and prunes
// dirtyPathSeq entries satisfied by verifiedSeq.
func (s *Store) markPathsDeleted(paths []string, verifiedSeq uint64) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		delete(s.verifiedPathSeq, p)
		if cur, ok := s.dirtyPathSeq[p]; ok && cur <= verifiedSeq {
			delete(s.dirtyPathSeq, p)
		}
	}
}

// settleAbsentPaths prunes dirtyPathSeq and verifiedPathSeq entries for paths
// absent from a complete whole-folder scan up to verifiedSeq, preserving newer
// invalidations (> verifiedSeq) and unsettled/unreadable paths.
func pathUnsettled(rel string, unsettled []DeclarationFileError) bool {
	for _, e := range unsettled {
		if PathInSubtree(rel, e.Path) {
			return true
		}
	}
	return false
}

func (s *Store) settleAbsentPaths(present map[string]struct{}, unsettled []DeclarationFileError, verifiedSeq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, seq := range s.dirtyPathSeq {
		if seq > verifiedSeq {
			continue
		}
		if _, found := present[p]; found {
			continue
		}
		if pathUnsettled(p, unsettled) {
			continue
		}
		delete(s.dirtyPathSeq, p)
		delete(s.verifiedPathSeq, p)
	}
	for p := range s.verifiedPathSeq {
		if _, found := present[p]; found {
			continue
		}
		if pathUnsettled(p, unsettled) {
			continue
		}
		if cur, ok := s.dirtyPathSeq[p]; ok && cur > verifiedSeq {
			continue
		}
		delete(s.verifiedPathSeq, p)
	}
}

// A catalog instance or watch generation is meaningful only to the process
// holding the live reader. A persisted declaration revision alone is not proof.
type coverageProof struct {
	boundary           string
	watch              WatchProof
	catalog            bool
	instance, revision uint64
}

func currentProof(ctx context.Context, req Query, idx CleanIndex) coverageProof {
	if idx != nil {
		instance, revision, ok := idx.ValidateCoverage(ctx)
		if ok && instance == idx.Instance() && revision == idx.Revision() {
			return coverageProof{boundary: req.Boundary.Identity, catalog: true, instance: instance, revision: revision}
		}
	} else if req.WatchState != nil {
		return coverageProof{boundary: req.Boundary.Identity, watch: req.WatchState(ctx)}
	}
	return coverageProof{}
}

func (p coverageProof) valid() bool { return p.catalog || p.watch.Valid }

type coverageSnapshot struct {
	id            uint64
	proof         coverageProof
	parserVersion string
	revision      uint64
	verifiedSeq   uint64
	verifiedScope int
	owedReads     []string
	admitsKey     string
	retry         bool
}

func (s *Store) hasDirtyAfterLocked(verifiedSeq uint64) bool {
	if s.invalidationSeq > verifiedSeq || s.dirtyAllSeq > verifiedSeq {
		return true
	}
	for _, seq := range s.dirtyPathSeq {
		if seq > verifiedSeq {
			return true
		}
	}
	return false
}

func (s *Store) recordCoverage(ws coverageSnapshot) {
	if len(ws.owedReads) > 0 {
		owed := slices.Clone(ws.owedReads)
		slices.Sort(owed)
		ws.owedReads = slices.Compact(owed)
	} else {
		ws.owedReads = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired || s.hasDirtyAfterLocked(ws.verifiedSeq) {
		return
	}
	s.coverageID++
	ws.id = s.coverageID
	// Independent scopes do not prove their union.
	s.coverage = &ws
}

func (s *Store) matchesCoverage(proof coverageProof, meta metaRecord, req Query) (uint64, uint64, []string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := s.coverage
	if s.retired || ws == nil || !proof.valid() || ws.proof != proof ||
		ws.parserVersion != meta.parserVersion || ws.revision != meta.revision ||
		req.Scope.Mask()&^ws.verifiedScope != 0 || s.hasDirtyAfterLocked(ws.verifiedSeq) ||
		(ws.retry && !req.WarmOnly) || (ws.admitsKey != "" && ws.admitsKey != req.facts.AdmitsKey) {
		return 0, 0, nil, false
	}
	return ws.verifiedSeq, ws.id, slices.Clone(ws.owedReads), true
}

func (s *Store) invalidate() {
	s.markDirty(nil)
}

func (s *Store) invalidations() uint64 {
	return s.currentInvalidationSeq()
}

func (s *Store) updateCoverageOwed(snapshotID, verifiedSeq, newRevision uint64, resolvedPaths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := s.coverage
	if s.retired || ws == nil || ws.id != snapshotID || ws.verifiedSeq != verifiedSeq || s.hasDirtyAfterLocked(verifiedSeq) {
		return
	}
	if newRevision > ws.revision {
		ws.revision = newRevision
	}
	if len(resolvedPaths) == 0 || len(ws.owedReads) == 0 {
		return
	}
	resolved := make(map[string]struct{}, len(resolvedPaths))
	for _, p := range resolvedPaths {
		resolved[p] = struct{}{}
	}
	remaining := ws.owedReads[:0]
	for _, p := range ws.owedReads {
		if _, ok := resolved[p]; !ok {
			remaining = append(remaining, p)
		}
	}
	if len(remaining) == 0 {
		ws.owedReads = nil
	} else {
		ws.owedReads = slices.Clone(remaining)
	}
}
