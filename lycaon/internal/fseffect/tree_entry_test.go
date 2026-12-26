package fseffect

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTreeEntryPreservesPathBytes(t *testing.T) {
	var raw [256]byte
	for i := range raw {
		raw[i] = byte(i)
	}
	for _, entry := range []TreeEntry{
		{Rel: string(raw[:]), Kind: "file", Mode: 0o640, Size: 42, SHA256: "digest"},
		{Rel: "link", Kind: "symlink", Target: string(raw[:])},
	} {
		data, err := json.Marshal(entry)
		testutil.FailErr(t, "marshal tree entry", err)
		var got TreeEntry
		if err := json.Unmarshal(data, &got); err != nil || got != entry {
			t.Fatalf("entry after restart = %+v, %v, want %+v", got, err, entry)
		}
	}
}

func TestDamagedTreeEntryKeepsLastKnownPath(t *testing.T) {
	before := TreeEntry{Rel: "draft", Kind: "dir"}
	for _, raw := range []string{
		`{"rel":"!","kind":"file"}`,
		`{"rel":null,"kind":"file"}`,
		`{"rel":"YQ==","kind":"symlink"}`,
		`{"rel":"YQ==","kind":"symlink","target":"!"}`,
	} {
		got := before
		if err := json.Unmarshal([]byte(raw), &got); err == nil || got != before {
			t.Fatalf("damaged record %s gave %+v, %v", raw, got, err)
		}
	}
}
