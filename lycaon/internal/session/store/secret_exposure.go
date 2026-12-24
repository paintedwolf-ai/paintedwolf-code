package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

type secretExposureCount struct {
	n    int
	warm bool
}

func (ev *sqlEvidence) SessionSecretExposure(ctx context.Context, sessionID string) (bool, error) {
	s := ev.core
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	s.secretExposureMu.Lock()
	defer s.secretExposureMu.Unlock()
	if cached, ok := s.secretExposureRecords.Load(sessionID); ok && cached.warm {
		return cached.n > 0, nil
	}
	n, err := countSecretExposureRecords(ctx, s, sessionID)
	if err != nil {
		return false, err
	}
	s.secretExposureRecords.Store(sessionID, secretExposureCount{n: n, warm: true})
	return n > 0, nil
}

func countSecretExposureRecords(ctx context.Context, s *sqlCore, sessionID string) (int, error) {
	ev, err := loadLedger(ctx, s, s.queries, sessionID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, rec := range ev.Handles {
		if evidence.RecordMarksSecretExposure(rec) {
			n++
		}
	}
	return n, nil
}

func bumpSecretExposure(s *sqlCore, sessionID string, rec evidence.Record) {
	if !evidence.RecordMarksSecretExposure(rec) {
		return
	}
	s.secretExposureMu.Lock()
	defer s.secretExposureMu.Unlock()
	if cached, ok := s.secretExposureRecords.Load(sessionID); ok && cached.warm {
		cached.n++
		s.secretExposureRecords.Store(sessionID, cached)
		return
	}
	s.secretExposureRecords.Delete(sessionID)
}

func invalidateSecretExposure(s *sqlCore, sessionID string) {
	s.secretExposureMu.Lock()
	defer s.secretExposureMu.Unlock()
	s.secretExposureRecords.Delete(sessionID)
}

func (ev *sqlEvidence) SeedSecretExposure(ctx context.Context, sessionID string) error {
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, inheritSecretExposureRecord())
}

func inheritSecretExposureRecord() evidence.Record {
	return evidence.Record{
		Handle:   evidence.InheritSecretExposureHandle,
		Kind:     "file",
		Fidelity: evidence.FidelityStructured,
	}
}

// MarkSecretExposureOnRead records that the session read the credential file at
// path. Which files hold credentials is decided where the file is read.
func (ev *sqlEvidence) MarkSecretExposureOnRead(ctx context.Context, sessionID, path string) error {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if path == "" {
		return errors.New("secret exposure needs the file that was read")
	}
	sum := sha256.Sum256([]byte(path))
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, evidence.Record{
		Handle:   evidence.SecretExposureHandlePrefix + hex.EncodeToString(sum[:8]),
		Kind:     "file",
		Fidelity: evidence.FidelityStructured,
		Path:     path,
	})
}
