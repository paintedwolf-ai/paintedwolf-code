package evidence

import (
	"strings"
	"sync"
)

// UncreditedRecordEntry captures structured provenance for an evidence-bearing
// record relation read that did not earn delivery credit.
type UncreditedRecordEntry struct {
	Relation     string
	EvidenceKind string
	Reason       string
	RecordID     string
	DirectQuery  string
}

// ResolvedUncreditedCitation is the scoped uncredited-read explanation bound
// to a specific citation rejection when an unambiguous association exists.
type ResolvedUncreditedCitation struct {
	Reason      string
	Relation    string
	DirectQuery string
}

var uncreditedRecords = struct {
	mu       sync.RWMutex
	sessions map[string][]UncreditedRecordEntry
}{
	sessions: map[string][]UncreditedRecordEntry{},
}

// RecordUncreditedRecord records an uncredited record read for sessionID.
func RecordUncreditedRecord(sessionID string, entry UncreditedRecordEntry) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || entry.Relation == "" || entry.Reason == "" {
		return
	}
	uncreditedRecords.mu.Lock()
	defer uncreditedRecords.mu.Unlock()
	list := uncreditedRecords.sessions[sessionID]
	for i := range list {
		if list[i].Relation == entry.Relation && list[i].RecordID == entry.RecordID {
			list[i] = entry
			uncreditedRecords.sessions[sessionID] = list
			return
		}
	}
	uncreditedRecords.sessions[sessionID] = append(list, entry)
}

// RecordCreditedRecord clears matching uncredited entries for relation/recordID
// in sessionID after a credited delivery commits, so a later successful read
// cannot be blamed by an earlier uncredited attempt.
func RecordCreditedRecord(sessionID, relation, recordID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || relation == "" {
		return
	}
	uncreditedRecords.mu.Lock()
	defer uncreditedRecords.mu.Unlock()
	list := uncreditedRecords.sessions[sessionID]
	if len(list) == 0 {
		return
	}
	kept := list[:0]
	for _, e := range list {
		if e.Relation == relation && (e.RecordID == "" || e.RecordID == recordID) {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		delete(uncreditedRecords.sessions, sessionID)
		return
	}
	uncreditedRecords.sessions[sessionID] = kept
}

// ClearUncreditedRecords removes all uncredited record state for sessionID.
func ClearUncreditedRecords(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	uncreditedRecords.mu.Lock()
	delete(uncreditedRecords.sessions, sessionID)
	uncreditedRecords.mu.Unlock()
}

// ResolveUncreditedCitation scopes an uncredited record read to the specific
// ungrounded handles of a citation rejection. It omits the reason when no
// handle associates with an active uncredited record read or when multiple
// incompatible uncredited reads make attribution ambiguous.
func ResolveUncreditedCitation(sessionID string, ungroundedHandles []string, allowDirectQuery func(relation string) bool) (ResolvedUncreditedCitation, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(ungroundedHandles) == 0 {
		return ResolvedUncreditedCitation{}, false
	}
	uncreditedRecords.mu.RLock()
	entries := append([]UncreditedRecordEntry(nil), uncreditedRecords.sessions[sessionID]...)
	uncreditedRecords.mu.RUnlock()
	if len(entries) == 0 {
		return ResolvedUncreditedCitation{}, false
	}

	var matched []UncreditedRecordEntry
	for _, raw := range ungroundedHandles {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if rel, id, ok := ParseRecordSourcePin(h); ok {
			for _, e := range entries {
				if e.Relation == rel && (e.RecordID == "" || e.RecordID == id) {
					matched = append(matched, e)
				}
			}
			continue
		}
		kind, wildcard := handleRecordEvidenceKind(h)
		if kind == "" && !wildcard {
			continue
		}
		for _, e := range entries {
			if wildcard || (e.EvidenceKind != "" && e.EvidenceKind == kind) {
				matched = append(matched, e)
			}
		}
	}
	if len(matched) == 0 {
		return ResolvedUncreditedCitation{}, false
	}

	first := matched[0]
	for _, m := range matched[1:] {
		if m.Relation != first.Relation || m.Reason != first.Reason {
			return ResolvedUncreditedCitation{}, false
		}
	}
	query := ""
	if first.DirectQuery != "" && allowDirectQuery != nil && allowDirectQuery(first.Relation) {
		query = first.DirectQuery
	}
	return ResolvedUncreditedCitation{
		Reason:      first.Reason,
		Relation:    first.Relation,
		DirectQuery: query,
	}, true
}

func handleRecordEvidenceKind(handle string) (kind string, commandWildcard bool) {
	prefix, _, ok := strings.Cut(handle, "#")
	if !ok {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(prefix)) {
	case "recall":
		return "recall", false
	case "scan":
		return "scan", false
	case "history", "provenance":
		return "provenance", false
	case "command":
		return "", true
	default:
		return "", false
	}
}
