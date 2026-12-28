package events

import (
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

// CanonicalWireEventID validates or translates an outbox/publish event ID into
// its canonical RFC 4122 UUID wire form. Only known historical shared_findings:
// rows in the findings topic and shared_findings facet are deterministically
// mapped to UUIDv5; all other non-UUID values are rejected.
func CanonicalWireEventID(topic api.EventTopic, key PublishKey) (string, bool) {
	raw := strings.TrimSpace(key.EventID)
	if raw == "" {
		return "", true
	}
	if u, err := uuid.Parse(raw); err == nil {
		return u.String(), true
	}
	if topic == api.EventTopicFindings &&
		strings.TrimSpace(key.Facet) == "shared_findings" &&
		strings.TrimSpace(key.Session) != "" &&
		strings.HasPrefix(raw, SharedFindingsEventIDPrefix) &&
		len(raw) > len(SharedFindingsEventIDPrefix) {
		return uuid.NewSHA1(sharedFindingsEventNamespace, []byte(raw)).String(), true
	}
	return "", false
}
