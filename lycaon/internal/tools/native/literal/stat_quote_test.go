package literal

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gnuref"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

func TestStatQuotedNames(t *testing.T) {
	h := formHarness(t)
	reference, available := gnuref.GNUReference(t.Context(), "stat", gnuref.GNUCoreutils, "v9.12")
	if available {
		t.Logf("checking stat name rendering against %s", reference)
	}
	for name, want := range map[string]string{
		"input": "input", "two words": "'two words'", "can't": `"can't"`, "cost'$5": `'cost'\''$5'`,
		"line\nbreak": `'line'$'\n''break'`, "{": "'{'", "日本語": "日本語",
		"#can't": `"#can't"`, "~can't": `"~can't"`, "a#b'c": `'a#b'\''c'`,
		"bad\xffbyte": `'bad'$'\377''byte'`, "tab\t\nend": `'tab'$'\t\n''end'`,
		"link to target": `'link to target' -> "can't"`,
	} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "link to target":
				linkAt(t, "can't", filepath.Join(h.root, name), fixtureTime)
			case "input":
			case "bad\xffbyte":
				err := os.WriteFile(filepath.Join(h.root, name), []byte("x"), 0o644)
				if errors.Is(err, syscall.EILSEQ) {
					// The filesystem stores only UTF-8 names (APFS), so no such file can exist.
					if got := nativeutility.ShellEscape(name); got != want {
						t.Fatalf("ShellEscape(%q) = %q, want %q", name, got, want)
					}
					return
				}
				testutil.FailErr(t, "write "+name, err)
			default:
				seed(t, h.root, map[string]string{name: "x"})
			}
			h.exec("", "stat", "-c", "%N", name).expect(t, "explicit name", want+"\n", "", 0)
			header := "  File: " + want
			result := h.exec("", "stat", name)
			if got, _, _ := strings.Cut(result.stdout, "\n"); got != header {
				t.Fatalf("name header %q, want %q", got, header)
			}
			if available {
				for _, args := range [][]string{{"-c", "%N", name}, {name}} {
					cmd := exec.CommandContext(t.Context(), reference, args...)
					cmd.Dir, cmd.Env = h.root, []string{"LC_ALL=C.UTF-8", "TZ=UTC"}
					out, err := cmd.Output()
					testutil.FailErr(t, "reference stat", err)
					first, _, _ := strings.Cut(string(out), "\n")
					expected := want
					if len(args) == 1 {
						expected = header
					}
					if first != expected {
						t.Fatalf("reference stat %q: got %q, want %q", args, first, expected)
					}
				}
			}
		})
	}
}
