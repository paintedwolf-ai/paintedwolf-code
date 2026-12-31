package logview

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Listing and following must agree on which lines count, or a followed row's
// number opens another prompt.
func TestListedAndFollowedRowsShareTheLineLimit(t *testing.T) {
	const limit = 64
	line := func(session string, size int) string {
		body := `{"session_id":"` + session + `","agent_type":"`
		return body + strings.Repeat("a", size-len(body)-len(`"}`)) + `"}`
	}
	content := line("exact", limit) + "\n" +
		line("over", limit+1) + "\n" +
		line("exact-crlf", limit) + "\r\n" +
		line("over-crlf", limit+1) + "\r\n" +
		"\n" + line("last", limit) + "\n"
	path := filepath.Join(t.TempDir(), "llm-requests.jsonl")
	writeChunkFile(t, path, content, false)

	listed, err := readJSONLBounded[LLMRecord](strings.NewReader(content), limit)
	testutil.FailErr(t, "list rows", err)
	tail := NewTailer[LLMRecord](path, true)
	tail.SetMaxLineBytes(limit)
	followed, _, err := tail.PollChunk(DefaultFollowChunkBytes, DefaultFollowChunkRecords)
	testutil.FailErr(t, "follow rows", err)

	want := []string{"exact", "exact-crlf", "last"}
	for name, rows := range map[string][]LLMRecord{"listed": listed, "followed": followed} {
		var got []string
		for _, row := range rows {
			got = append(got, row.SessionID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s rows = %q, want %q", name, got, want)
		}
	}
}
