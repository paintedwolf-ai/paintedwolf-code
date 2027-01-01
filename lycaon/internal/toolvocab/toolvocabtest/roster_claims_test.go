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

	wantOwn := strings.Join([]string{
		"Intro the reader owns.",
		"- **`scout`** finds files",
		"- **`stranger`** is not an agent",
		"  stays with the reader",
		"",
		"- **`builder`** edits code",
		"",
		"  indented after a blank line stays with the reader",
	}, "\n")
	if got.Own != wantOwn {
		t.Fatalf("Own =\n%q\nwant:\n%q", got.Own, wantOwn)
	}
	wantRows := []RosterRowClaim{
		{
			AgentID: "scout",
			Row:     "- **`scout`** finds files",
			Under:   "  uses list_files\n  uses read_file",
		},
		{
			AgentID: "builder",
			Row:     "- **`builder`** edits code",
			Under:   "  uses write_file",
		},
	}
	if !slices.Equal(got.Rows, wantRows) {
		t.Fatalf("Rows = %+v, want %+v", got.Rows, wantRows)
	}
}

func TestSplitRosterClaimsGivesOneLineToEachAgentItNames(t *testing.T) {
	got := SplitRosterClaims("- **`scout`**, **`builder`**\n  uses ask", map[string]bool{"scout": true, "builder": true})
	if len(got.Rows) != 2 || got.Rows[0].AgentID != "scout" || got.Rows[1].AgentID != "builder" ||
		got.Rows[0].Under != "  uses ask" || got.Rows[1].Under != "  uses ask" {
		t.Fatalf("rows = %+v", got.Rows)
	}
}
