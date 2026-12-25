package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/protectedpath"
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

// MarkSecretExposureOnRead records content delivered from a credential file, or
// a private key delivered under the name of a public one.
func (ev *sqlEvidence) MarkSecretExposureOnRead(ctx context.Context, sessionID, relPath string) error {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" || !protectedpath.IsCredentialFile(rel) && !protectedpath.IsPublicKeyFile(rel) {
		return nil
	}
	rec := secretExposureRecord(rel)
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, rec)
}

func secretExposureReadRecord(relPath, content string) (evidence.Record, bool) {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" || !protectedpath.HoldsCredentials(rel, content) {
		return evidence.Record{}, false
	}
	return secretExposureRecord(rel), true
}

func secretExposureRecord(rel string) evidence.Record {
	sum := sha256.Sum256([]byte(rel))
	return evidence.Record{
		Handle:     evidence.SecretExposureHandlePrefix + hex.EncodeToString(sum[:8]),
		Kind:       "file",
		Fidelity:   evidence.FidelityStructured,
		Path:       rel,
		SourceTool: "read",
	}
}

func evidencePathArg(args map[string]any) string {
	if args == nil {
		return ""
	}
	raw, _ := args["path"].(string)
	return filepath.ToSlash(strings.TrimSpace(raw))
}
