package store

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// untrustedCount tracks the cached count and initialization state.
type untrustedCount struct {
	n    int
	warm bool
}

// SessionUntrustedContent reads the cache with a background context for session
// event projection. Because SessionEvent omits false on the wire and Den does
// not clear an untrusted mark when omitted, a read error logs and returns false
// so the event stream does not stamp an unverified untrusted claim.
func (ev *sqlEvidence) SessionUntrustedContent(sessionID string) bool {
	value, err := sessionUntrustedContentResultSQL(context.Background(), ev.core, sessionID)
	if err != nil {
		slog.Warn("session untrusted content read failed; omitting claim", "session_id", sessionID, "error", err)
		return false
	}
	return value
}

func (ev *sqlEvidence) SessionUntrustedContentResult(ctx context.Context, sessionID string) (bool, error) {
	return sessionUntrustedContentResultSQL(ctx, ev.core, sessionID)
}

func sessionUntrustedContentResultSQL(ctx context.Context, s *sqlCore, sessionID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	s.untrustedMu.Lock()
	defer s.untrustedMu.Unlock()
	if cached, ok := s.untrustedRecords.Load(sessionID); ok && cached.warm {
		return cached.n > 0, nil
	}
	n, err := countUntrustedRecords(ctx, s, sessionID)
	if err != nil {
		return false, err
	}
	s.untrustedRecords.Store(sessionID, untrustedCount{n: n, warm: true})
	return n > 0, nil
}

func countUntrustedRecords(ctx context.Context, s *sqlCore, sessionID string) (int, error) {
	n, err := s.queries.HasUntrustedEvidence(ctx, sessionID)
	if err != nil || n == 0 {
		return 0, err
	}
	return 1, nil
}

func bumpUntrusted(s *sqlCore, sessionID string, rec evidence.Record) {
	if !evidence.RecordMarksUntrustedContent(rec) {
		return
	}
	s.untrustedMu.Lock()
	defer s.untrustedMu.Unlock()
	if cached, ok := s.untrustedRecords.Load(sessionID); ok && cached.warm {
		cached.n++
		s.untrustedRecords.Store(sessionID, cached)
		return
	}
	// A cold cache rebuilds from durable rows.
	s.untrustedRecords.Delete(sessionID)
}

func invalidateUntrusted(s *sqlCore, sessionID string) {
	s.untrustedMu.Lock()
	defer s.untrustedMu.Unlock()
	s.untrustedRecords.Delete(sessionID)
}

func (ev *sqlEvidence) SeedUntrustedContent(ctx context.Context, sessionID string) error {
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, inheritUntrustedRecord())
}

func inheritUntrustedRecord() evidence.Record {
	return evidence.Record{
		Handle:   evidence.InheritUntrustedHandle,
		Kind:     "web",
		Shape:    evidence.ShapeURL,
		Fidelity: evidence.FidelityStructured,
	}
}

func (ev *sqlEvidence) SessionContacts(sessionID string) map[string]evidence.Contact {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	ledger, err := loadLedger(context.Background(), ev.core, ev.core.queries, sessionID)
	if err != nil {
		return nil
	}
	return evidence.ContactsFromLedger(ledger)
}

func (ev *sqlEvidence) SessionURLStanding(ctx context.Context, sessionID, rawURL string) evidence.URLStanding {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return evidence.URLUnknown
	}
	ledger, err := loadLedger(ctx, ev.core, ev.core.queries, sessionID)
	if err != nil {
		return evidence.URLUnknown
	}
	return evidence.StandingOfURL(ledger, rawURL)
}

// RecordContact adds an allowed dial to the chat's contacts.
func (ev *sqlEvidence) RecordContact(ctx context.Context, sessionID, host string, contact evidence.Contact) error {
	rec, ok := evidence.ContactRecord(contact, host)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, rec)
}
