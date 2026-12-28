package events

import (
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"
)

// SharedFindingsEventIDPrefix is the historical non-UUID event_id prefix
// previously written to event_outbox for shared_findings notifications.
const SharedFindingsEventIDPrefix = "shared_findings:"

// sharedFindingsEventNamespace is the fixed UUIDv5 namespace for deterministic
// shared_findings event identities.
var sharedFindingsEventNamespace = uuid.MustParse("c3b2d6f1-7a9e-5d4b-8f2a-1e6c9d0b4a73")

// SharedFindingsEventID derives the deterministic canonical UUIDv5 for a
// shared_findings notification keyed by FormatFindingID(rootSession, seq).
func SharedFindingsEventID(findingKey string) string {
	return uuid.NewSHA1(sharedFindingsEventNamespace, []byte(SharedFindingsEventIDPrefix+findingKey)).String()
}

// isHistoricalSharedFindingsEventID reports whether raw matches the exact
// historical event_id grammar previously written by findings.SQLStore:
// "shared_findings:" + strings.TrimSpace(key.Session) + ":" + strconv.FormatInt(seq, 10)
// for a positive decimal sequence seq matching key.EntityRevision.
func isHistoricalSharedFindingsEventID(raw string, key PublishKey) bool {
	session := strings.TrimSpace(key.Session)
	if session == "" || strings.TrimSpace(key.Facet) != "shared_findings" || key.EntityRevision == 0 {
		return false
	}
	suffix, ok := strings.CutPrefix(raw, SharedFindingsEventIDPrefix)
	if !ok {
		return false
	}
	rawSeq, ok := strings.CutPrefix(suffix, session+":")
	if !ok || rawSeq == "" {
		return false
	}
	seq, err := strconv.ParseInt(rawSeq, 10, 64)
	if err != nil || seq <= 0 || strconv.FormatInt(seq, 10) != rawSeq {
		return false
	}
	return uint64(seq) == key.EntityRevision
}

// CanonicalWireEventID validates or translates an outbox event ID into its
// canonical RFC 4122 UUID wire form. Only exact historical shared_findings:
// rows matching the findings topic, shared_findings facet, row session, and
// positive decimal sequence revision are deterministically mapped to UUIDv5;
// all other non-UUID values are rejected.
func CanonicalWireEventID(topic api.EventTopic, key PublishKey) (string, bool) {
	raw := strings.TrimSpace(key.EventID)
	if raw == "" {
		return "", true
	}
	if u, err := uuid.Parse(raw); err == nil {
		return u.String(), true
	}
	if topic == api.EventTopicFindings && isHistoricalSharedFindingsEventID(raw, key) {
		return uuid.NewSHA1(sharedFindingsEventNamespace, []byte(raw)).String(), true
	}
	return "", false
}
