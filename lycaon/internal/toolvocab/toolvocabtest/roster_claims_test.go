package toolvocabtest

import (
	"slices"
	"strings"
	"testing"
)

// The split partitions the text: every line lands either in the reader's own
// text or under exactly one known agent's row, and only a known agent's row
// takes the indented lines that follow it.
func TestSplitRosterClaimsPartitionsLinesByNamedAgent(t *testing.T) {
	agents := map[string]bool{"scout": true, "builder": true}
	text := strings.Join([]string{
		"Intro the reader owns.",
		"- **`scout`** finds files",
		"  uses list_files",
		"  uses read_file",
		"- **`stranger`** is not an agent",
		"  stays with the reader",
		"",
		"- **`builder`** edits code",
		"  uses write_file",
		"",
		"  indented after a blank line stays with the reader",
	}, "\n")

	got := SplitRosterClaims(text, agents)

	var ids []string
	for _, row := range got.Rows {
		ids = append(ids, row.AgentID)
		if !strings.Contains(got.Own, row.Row) {
			t.Errorf("row %q left the reader's own text", row.Row)
		}
		for _, line := range strings.Split(row.Under, "\n") {
			if !strings.HasPrefix(line, "  ") {
				t.Errorf("agent %s took unindented line %q", row.AgentID, line)
			}
		}
	}
	if want := []string{"scout", "builder"}; !slices.Equal(ids, want) {
		t.Fatalf("rows = %v, want %v", ids, want)
	}

	own := strings.Split(got.Own, "\n")
	parts := slices.Clone(own)
	for _, row := range got.Rows {
		parts = append(parts, strings.Split(row.Under, "\n")...)
	}
	all := strings.Split(text, "\n")
	slices.Sort(parts)
	slices.Sort(all)
	if !slices.Equal(parts, all) {
		t.Fatalf("own and agent lines do not partition the text:\n got %q\nwant %q", parts, all)
	}
	for _, kept := range []string{"  stays with the reader", "  indented after a blank line stays with the reader"} {
		if !slices.Contains(own, kept) {
			t.Errorf("%q should stay with the reader", kept)
		}
	}
}
