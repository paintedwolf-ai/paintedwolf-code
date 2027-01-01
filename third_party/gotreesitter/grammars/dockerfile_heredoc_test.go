//go:build !grammar_subset || grammar_subset_dockerfile

package grammars

import (
	"strings"
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

// Docker ends a heredoc only at a line that is exactly its word.
func TestDockerfileHeredocEndsAtItsWholeWord(t *testing.T) {
	lang := DockerfileLanguage()
	for _, c := range []struct {
		name, open, body, end string
		lines                 int
		broken                bool
	}{
		{name: "longer word", open: "<<EOF", body: "EOF_MORE\n", end: "EOF", lines: 1},
		{name: "text after the word", open: "<<EOF", body: "EOF foo\n", end: "EOF", lines: 1},
		{name: "plain", open: "<<EOF", body: "a\nb\n", end: "EOF", lines: 2},
		{name: "tabs before a stripped end", open: "<<-EOF", body: "\ta\n", end: "\tEOF", lines: 1},
		{name: "blanks before a stripped end", open: "<<-EOF", body: "  EOF\n", end: "EOF", lines: 1},
		{name: "no word", open: "<<", body: "a\n", end: "b", broken: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := "FROM a\nRUN " + c.open + "\n" + c.body + c.end + "\nRUN b\n"
			tree, err := gotreesitter.NewParser(lang).Parse([]byte(src))
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Release()
			root := tree.RootNode()
			if root.HasError() != c.broken {
				t.Fatalf("broken = %v: %s", root.HasError(), root.SExpr(lang))
			}
			if c.broken {
				return
			}
			text := root.SExpr(lang)
			if n := strings.Count(text, "(heredoc_line)"); n != c.lines {
				t.Errorf("%d lines, want %d: %s", n, c.lines, text)
			}
			if strings.Count(text, "(heredoc_end)") != 1 || strings.Count(text, "(run_instruction") != 2 {
				t.Errorf("heredoc is not closed at its word: %s", text)
			}
		})
	}
}
