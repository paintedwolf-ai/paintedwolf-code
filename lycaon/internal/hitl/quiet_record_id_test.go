package hitl_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
)

// Every quiet record ID the host writes reads back as a quiet record.
func TestQuietRecordIDsReadAsQuietRecords(t *testing.T) {
	for _, chat := range []string{"chat-1", " chat-2 "} {
		for _, key := range []string{"command:git", "path:/tmp"} {
			for _, ttl := range []int{-1, 0, 3600} {
				if id := hitl.QuietRecordID(chat, key, ttl); !hitl.IsQuietRecordID(id) {
					t.Fatalf("QuietRecordID(%q, %q, %d) = %q is not a quiet record ID", chat, key, ttl, id)
				}
			}
		}
	}
}
