package ptyinput

import (
	"strings"
	"testing"
)

func TestDecodeLinesRendersTypedCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{"single command", "aws s3 rb s3://old{Enter}", []string{"aws s3 rb s3://old"}},
		{"literal newline", "cd /tmp\naws s3 rb s3://old\n", []string{"cd /tmp", "aws s3 rb s3://old"}},
		{"no trailing enter", "aws s3 rb s3://old", []string{"aws s3 rb s3://old"}},
		{"answering a prompt", "y{Enter}", []string{"y"}},
		{"erase", "aws s3 lss{Backspace}{Enter}", []string{"aws s3 ls"}},
		{"kill line", "aws s3 rb s3://old{Ctrl-U}aws s3 ls{Enter}", []string{"aws s3 ls"}},
		{"word erase", "aws s3 rb s3://old{Ctrl-W}s3://new{Enter}", []string{"aws s3 rb s3://new"}},
		{"interrupt discards", "aws s3 rb s3://old{Ctrl-C}", nil},
		{"arrows carry no text", "{Up}{Down}ls{Enter}", []string{"ls"}},
		{"empty", "", nil},
		{"enter only", "{Enter}", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := DecodeLines(c.input)
			if len(got) != len(c.want) {
				t.Fatalf("DecodeLines(%q) = %q, want %q", c.input, got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("DecodeLines(%q) = %q, want %q", c.input, got, c.want)
				}
			}
		})
	}
}

// Text between the control tokens never decides which lines are judged: neither
// braces that name no token nor the length of what was typed before.
func TestDecodeLinesFindsTheLineBehindAnyText(t *testing.T) {
	t.Parallel()
	for _, before := range []string{"echo {F1}", "echo {", "echo {}", "echo {{x:1}}", strings.Repeat("ls\n", 400), strings.Repeat("a", 20000)} {
		got := DecodeLines(before + "{Enter}aws s3 rb s3://old{Enter}")
		if len(got) < 2 || got[len(got)-1] != "aws s3 rb s3://old" {
			t.Errorf("the last line is lost behind %d bytes starting %q", len(before), before[:min(len(before), 12)])
		}
	}
}
