package hitl

import "testing"

// Every quiet record ID the host writes reads back as a quiet record, and no
// quiet approval option ID, grant-shaped or truncated ID does.
func TestQuietRecordIDsReadAsQuietRecords(t *testing.T) {
	for _, chat := range []string{"chat-1", " chat-2 "} {
		for _, key := range []string{"command:git", "path:/tmp"} {
			for _, ttl := range []int{-1, 0, 3600} {
				id := QuietRecordID(chat, key, ttl)
				if !IsQuietRecordID(id) {
					t.Fatalf("QuietRecordID(%q, %q, %d) = %q is not a quiet record ID", chat, key, ttl, id)
				}
				for _, other := range []string{id[:len(id)-1], id + "A", "grant_" + id[len(quietRecordIDPrefix):]} {
					if IsQuietRecordID(other) {
						t.Fatalf("%q reads as a quiet record ID", other)
					}
				}
			}
			if option := quietOptionID(chat, []string{key}, ApprovalRungChat); IsQuietRecordID(option) {
				t.Fatalf("quiet option ID %q reads as a quiet record ID", option)
			}
		}
	}
}
