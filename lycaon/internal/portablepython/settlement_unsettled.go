package portablepython

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filelock"
)

// unfinished reports whether d left work that a later program must complete.
func (d SettlementDecision) unfinished() bool {
	return d.Decision == DatabaseCommitting || d.OverlayPending || d.OutboxCleanupPending
}

func (s *SettlementReceiptStore) track(d SettlementDecision) {
	switch {
	case s.unsettled == nil:
	case d.unfinished():
		s.unsettled[d.ExecutionID] = d.Scope
	default:
		delete(s.unsettled, d.ExecutionID)
	}
}

// Unsettled lists the receipts of one session that still have work to finish.
// It returns every receipt it could read with the errors for the others.
func (s *SettlementReceiptStore) Unsettled(projectID, sessionID string) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	if s.unsettled == nil {
		s.unsettled = map[string]SettlementScope{}
		for _, d := range s.inMem {
			s.track(d)
		}
		if s.dir != "" {
			errs = s.scanUnsettled()
		}
	}
	want := SettlementScope{ProjectID: projectID, SessionID: sessionID}.Normalized()
	var ids []string
	for id, scope := range s.unsettled {
		if scope.ProjectID == want.ProjectID && scope.SessionID == want.SessionID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, errors.Join(errs...)
}

func (s *SettlementReceiptStore) scanUnsettled() []error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return []error{err}
	}
	var errs []error
	for _, entry := range entries {
		id, receipt := strings.CutSuffix(entry.Name(), ".json")
		if !receipt || entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var d SettlementDecision
		if err := json.Unmarshal(raw, &d); err != nil {
			errs = append(errs, fmt.Errorf("receipt %s: %w", id, err))
			continue
		}
		if d.ExecutionID == id {
			s.track(d)
		}
	}
	return errs
}

// claim takes a receipt no running program holds, here or in another process.
func (s *SettlementReceiptStore) claim(executionID string) (func(), bool, error) {
	s.mu.Lock()
	if s.inflight[executionID] != nil {
		s.mu.Unlock()
		return nil, false, nil
	}
	slot := &inflightSlot{ch: make(chan struct{}, 1), refs: 1}
	slot.ch <- struct{}{}
	s.inflight[executionID] = slot
	s.mu.Unlock()
	release := func() { s.releaseSlot(executionID, slot) }
	if s.dir == "" {
		return release, true, nil
	}
	unlock, locked, err := s.tryFileLock(executionID)
	if err != nil || !locked {
		release()
		return nil, false, err
	}
	return func() { unlock(); release() }, true, nil
}

func (s *SettlementReceiptStore) releaseSlot(executionID string, slot *inflightSlot) {
	<-slot.ch
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.refs--
	if slot.refs == 0 {
		delete(s.inflight, executionID)
	}
}

func (s *SettlementReceiptStore) tryFileLock(executionID string) (func(), bool, error) {
	f, err := filelock.Open(filepath.Join(s.dir, ".locks", hashKey(executionID)+".lock"))
	if err != nil {
		return nil, false, fmt.Errorf("open settlement lock file: %w", err)
	}
	locked, err := filelock.TryExclusive(f)
	if err != nil || !locked {
		return nil, false, errors.Join(err, f.Close())
	}
	return func() { _ = filelock.Unlock(f); _ = f.Close() }, true, nil
}
