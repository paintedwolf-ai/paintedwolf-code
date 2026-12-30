package fzfhost

import (
	"io"
	"strings"
	"testing"

	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFzfHostCandidateClippingPreservesSelection(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		cols                  uint16
		option, item, visible string
	}{
		{"exact fit", 8, "", "abcde", "*> abcde"},
		{"default", 8, "", "abcdef", "*> abc··"},
		{"ascii", 8, "--no-unicode", "abcdef", "*> abc.."},
		{"custom", 8, "--ellipsis=…", "ébcdef", "*> ébcd…"},
		{"disabled", 8, "--ellipsis=", "abcdef", "*> abcde"},
		{"combining mark", 8, "", "abe\u0301def", "*> abe\u0301··"},
		{"wide fits", 8, "", "a界def", "*> a界··"},
		{"wide clipped", 8, "", "ab界def", "*> ab··"},
		{"one cell", 4, "", "abcdef", "*> ·"},
		{"narrow marker", 2, "", "abcdef", "*>"},
		{"tab stop", 8, "--tabstop=4", "ab\tcd", "*> ab··"},
		{"family emoji", 8, "", "a👨‍👩‍👧‍👦bcd", "*> a👨‍👩‍👧‍👦··"},
		{"pointer only", 1, "", "abcdef", "*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := []string{"fzf", "--multi", "--pointer=*", "--marker=>"}
			if tc.option != "" {
				argv = append(argv, tc.option)
			}
			p, err := StartSession(t.Context(), SessionConfig{
				Argv: argv, Cwd: t.TempDir(), WinSize: lycexec.WinSize{Cols: tc.cols, Rows: 8}, Input: strings.NewReader(tc.item + "\n"),
			})
			testutil.FailErr(t, "start", err)
			defer p.Close()
			_, err = p.Write([]byte("\t\r"))
			testutil.FailErr(t, "select and accept", err)
			testutil.FailErr(t, "settle", p.Wait())
			data, err := io.ReadAll(p)
			testutil.FailErr(t, "read", err)
			frames := strings.Split(string(data), "\x1b[2J\x1b[H")
			if len(frames) < 3 || frames[len(frames)-1] != tc.item+"\n" {
				t.Fatalf("accepted record changed: %q", data)
			}
			if !strings.Contains(frames[len(frames)-2], "\r\n"+tc.visible+"\x1b[") {
				t.Fatalf("want candidate %q in %q", tc.visible, frames[len(frames)-2])
			}
		})
	}
}
