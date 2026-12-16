package editordoc

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An agent edit changes exactly the bytes it edits, whatever the file's line
// endings: across LF, CRLF, lone CR, mixed terminators and a missing final
// newline, with the edited line first, in the middle or last, every other byte
// on disk, terminators included, is the file's own.
func TestAgentEditChangesOnlyTheBytesItEditsAcrossLineEndings(t *testing.T) {
	classes := map[string][]string{
		"lf":            {"\n", "\n", "\n"},
		"crlf":          {"\r\n", "\r\n", "\r\n"},
		"cr":            {"\r", "\r", "\r"},
		"mixed_crlf_lf": {"\r\n", "\n", "\r\n"},
		"mixed_lf_crlf": {"\n", "\r\n", "\n"},
		"mixed_with_cr": {"\r\n", "\r", "\n"},
	}
	for name, terminators := range classes {
		for _, final := range []bool{true, false} {
			for target := range terminators {
				lines := []string{"alpha", "beta", "gamma"}
				lines[target] = "TARGET"
				var before strings.Builder
				for i, line := range lines {
					before.WriteString(line)
					if i < len(lines)-1 || final {
						before.WriteString(terminators[i])
					}
				}
				raw := before.String()
				want := strings.Replace(raw, "TARGET", "EDITED", 1)
				label := name + "/final_newline=" + map[bool]string{true: "yes", false: "no"}[final] + "/line=" + []string{"first", "middle", "last"}[target]
				t.Run(label, func(t *testing.T) {
					f := newAgentFixture(t, map[string]string{"f.txt": raw})
					doc, ok, err := f.service.OpenText(t.Context(), f.project.ID, sourcebranch.Trunk, f.rootID, "f.txt")
					testutil.FailErr(t, "open", err)
					if !ok || strings.Count(doc.Draft, "TARGET") != 1 {
						t.Fatalf("opened %q as %+v", raw, doc)
					}
					res, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(doc, strings.Replace(doc.Draft, "TARGET", "EDITED", 1)))
					testutil.FailErr(t, "apply", err)
					if got := f.disk(t, "f.txt"); !res.Saved || got != want {
						t.Fatalf("saved=%v disk=%q, want %q (before %q)", res.Saved, got, want, raw)
					}
				})
			}
		}
	}
}
