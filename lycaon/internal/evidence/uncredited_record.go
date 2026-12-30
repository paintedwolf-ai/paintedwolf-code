package evidence

import (
	"strings"
	"sync"
)

// UncreditedRecordEntry captures structured provenance for an evidence-bearing
// record relation read that did not earn delivery credit.
type UncreditedRecordEntry struct {
	Relation      string
	EvidenceKind  string
	Reason        string
	RecordID      string
	DirectQuery   string
	RootID        string
	ProgramID     string
	CommandHandle string
	Turn          int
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
// Entries from earlier turns are evicted when a newer turn records state.
func RecordUncreditedRecord(sessionID string, entry UncreditedRecordEntry) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || entry.Relation == "" || entry.Reason == "" {
		return
	}
	entry.ProgramID = strings.TrimSpace(entry.ProgramID)
	entry.CommandHandle = strings.TrimSpace(entry.CommandHandle)
	uncreditedRecords.mu.Lock()
	defer uncreditedRecords.mu.Unlock()
	list := uncreditedRecords.sessions[sessionID]
	if entry.Turn > 0 && len(list) > 0 {
		kept := list[:0]
		for _, e := range list {
			if e.Turn > 0 && e.Turn < entry.Turn {
				continue
			}
			kept = append(kept, e)
		}
		list = kept
	}
	for i := range list {
		if list[i].Turn == entry.Turn &&
			list[i].ProgramID == entry.ProgramID &&
			list[i].Relation == entry.Relation &&
			list[i].RecordID == entry.RecordID &&
			list[i].Reason == entry.Reason {
			if entry.CommandHandle == "" {
				entry.CommandHandle = list[i].CommandHandle
			}
			list[i] = entry
			uncreditedRecords.sessions[sessionID] = list
			return
		}
	}
	uncreditedRecords.sessions[sessionID] = append(list, entry)
}

// BindUncreditedCommandHandle binds the committed command observation handle
// (for example "command#4") to uncredited record entries emitted by programID.
func BindUncreditedCommandHandle(sessionID, programID, handle string) {
	sessionID = strings.TrimSpace(sessionID)
	programID = strings.TrimSpace(programID)
	handle = strings.TrimSpace(handle)
	if sessionID == "" || programID == "" || handle == "" {
		return
	}
	uncreditedRecords.mu.Lock()
	defer uncreditedRecords.mu.Unlock()
	list := uncreditedRecords.sessions[sessionID]
	for i := range list {
		if list[i].ProgramID == programID {
			list[i].CommandHandle = handle
		}
	}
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
// ungrounded handles of a citation rejection in currentTurn. It matches only a
// supported exact record identity ("record:<relation>/<identity>") or a bound
// command receipt handle ("command#<n>") from the same turn, and omits the
// reason when no link exists or when multiple distinct entries match.
func ResolveUncreditedCitation(sessionID string, currentTurn int, ungroundedHandles []string, allowDirectQuery func(relation, rootID string) bool) (ResolvedUncreditedCitation, bool) {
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

	type matchKey struct {
		relation      string
		recordID      string
		commandHandle string
		reason        string
	}
	seen := map[matchKey]bool{}
	var matched []UncreditedRecordEntry
	addMatch := func(e UncreditedRecordEntry) {
		k := matchKey{
			relation:      e.Relation,
			recordID:      e.RecordID,
			commandHandle: strings.ToLower(e.CommandHandle),
			reason:        e.Reason,
		}
		if seen[k] {
			return
		}
		seen[k] = true
		matched = append(matched, e)
	}

	for _, raw := range ungroundedHandles {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if rel, id, ok := ParseRecordSourcePin(h); ok {
			for _, e := range entries {
				if e.Turn == currentTurn && e.Relation == rel && e.RecordID != "" && e.RecordID == id {
					addMatch(e)
				}
			}
			continue
		}
		cmdHandle := h
		if base, _, hasLine := strings.Cut(h, ":"); hasLine && isCommandReceiptHandle(base) {
			cmdHandle = base
		}
		if isCommandReceiptHandle(cmdHandle) {
			for _, e := range entries {
				if e.Turn == currentTurn && e.CommandHandle != "" && strings.EqualFold(e.CommandHandle, cmdHandle) {
					addMatch(e)
				}
			}
		}
	}
	if len(matched) != 1 {
		return ResolvedUncreditedCitation{}, false
	}

	only := matched[0]
	query := ""
	if only.DirectQuery != "" && allowDirectQuery != nil && allowDirectQuery(only.Relation, only.RootID) {
		query = only.DirectQuery
	}
	return ResolvedUncreditedCitation{
		Reason:      only.Reason,
		Relation:    only.Relation,
		DirectQuery: query,
	}, true
}

func isCommandReceiptHandle(handle string) bool {
	prefix, suffix, ok := strings.Cut(handle, "#")
	return ok && strings.EqualFold(strings.TrimSpace(prefix), "command") && strings.TrimSpace(suffix) != ""
}
