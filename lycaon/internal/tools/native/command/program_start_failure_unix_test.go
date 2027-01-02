//go:build unix

package command_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// startFailure is a command word that starts nothing, with what Bash says of it.
type startFailure struct {
	word   string
	status int
	tried  string // the word after expansion
	reason string
	unset  []string
}

// startFailures is every way in which a command word can start nothing. The
// files it names are in dir.
func startFailures(t *testing.T, dir string) map[string]startFailure {
	t.Helper()
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(text), mode))
	}
	testutil.FailErr(t, "make a folder", os.Mkdir(filepath.Join(dir, "folder"), 0o755))
	testutil.FailErr(t, "make a loop", os.Symlink("loop", filepath.Join(dir, "loop")))
	write("plain", "text\n", 0o644)
	write("orphan", "#!/no/such/interpreter\n", 0o755)
	write("binary", "\x00\x01\x02\n", 0o755)
	write("unusable", "#!"+dir+"/plain\n", 0o755)
	write("rel-unusable", "#!./plain\n", 0o755)
	write("rel-orphan", "#!./no-such-interpreter\n", 0o755)
	long := "./" + strings.Repeat("n", 300)
	failures := map[string]startFailure{
		"no such command":                     {word: "no-such-command", status: 127, tried: "no-such-command", reason: "command not found"},
		"missing file":                        {word: "./missing", status: 127, tried: "./missing", reason: "No such file or directory"},
		"missing interpreter":                 {word: "./orphan", status: 126, tried: "./orphan", reason: "/no/such/interpreter: bad interpreter: No such file or directory"},
		"interpreter not executable":          {word: "./unusable", status: 126, tried: "./unusable", reason: dir + "/plain: bad interpreter: Permission denied"},
		"relative interpreter not executable": {word: "./rel-unusable", status: 126, tried: "./rel-unusable", reason: "./plain: bad interpreter: Permission denied"},
		"relative missing interpreter":        {word: "./rel-orphan", status: 126, tried: "./rel-orphan", reason: "./no-such-interpreter: bad interpreter: No such file or directory"},
		"folder":                              {word: "./folder", status: 126, tried: "./folder", reason: "Is a directory"},
		"folder with a slash":                 {word: `"$PWD/folder/"`, status: 126, tried: dir + "/folder/", reason: "Is a directory"},
		"not executable":                      {word: "./plain", status: 126, tried: "./plain", reason: "Permission denied"},
		"below a file":                        {word: "./plain/x", status: 126, tried: "./plain/x", reason: "Not a directory"},
		"links in a circle":                   {word: "./loop", status: 126, tried: "./loop", reason: "Too many levels of symbolic links"},
		"name too long":                       {word: long, status: 126, tried: long, reason: "File name too long"},
		"no program format":                   {word: "./binary", status: 126, tried: "./binary", reason: "Exec format error"},
		"empty":                               {word: `""`, status: 127, reason: "command not found"},
		"set to nothing":                      {word: `"$empty"`, status: 127, reason: "command not found"},
		"unset":                               {word: `"$gone"`, status: 127, reason: "command not found", unset: []string{"gone"}},
		"unset after a folder":                {word: `"$PWD/$gone"`, status: 126, tried: dir + "/", reason: "Is a directory", unset: []string{"gone"}},
		"unset before a name":                 {word: `"$gone/no-such-tool"`, status: 127, tried: "/no-such-tool", reason: "No such file or directory", unset: []string{"gone"}},
		"two unset names in a word":           {word: `"$gone$lost-tool"`, status: 127, tried: "-tool", reason: "command not found", unset: []string{"gone", "lost"}},
	}
	// A program that names its loader, as on Linux, can lack it.
	program, err := os.ReadFile("/bin/sh")
	testutil.FailErr(t, "read a program", err)
	if lacking := strings.Replace(string(program), "/ld-linux", "/no-linux", 1); lacking != string(program) {
		write("unloadable", lacking, 0o755)
		failures["missing loader"] = startFailure{word: "./unloadable", status: 127, tried: "./unloadable", reason: "cannot execute: required file not found"}
	}
	return failures
}

// startPlaces is every place in a script from which a command is started. Each
// prints the status that the script sees and goes on.
var startPlaces = map[string]string{
	"alone":        "%s scan .\necho \"after $?\"",
	"list":         "%s scan . || echo \"after $?\"",
	"condition":    "if %s scan .; then echo ran; else echo \"after $?\"; fi",
	"function":     "f() { %s scan .; }\nf\necho \"after $?\"",
	"subshell":     "( %s scan . )\necho \"after $?\"",
	"substitution": "x=$(%s scan .)\necho \"after $?\"",
	"pipeline":     "echo in | %s scan .\necho \"after $?\"",
	"job":          "%s scan . &\nwait $!\necho \"after $?\"",
}

var bashPosition = regexp.MustCompile(`(?m)^\S*bash: (line \d+: )?`)

// A command that does not start reads as in Bash, wherever the script starts it:
// stderr names what was tried with the reason, the status is Bash's, and the
// script goes on. The result names the variables without a value in its word.
func TestACommandThatDoesNotStartReadsAsInBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	testutil.FailErr(t, "find bash", err)
	// Older versions, such as the one macOS comes with, word some reasons otherwise.
	current := exec.Command(bash, "-c", "((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 503))").Run() == nil
	for _, place := range slices.Sorted(maps.Keys(startPlaces)) {
		t.Run(place, func(t *testing.T) {
			f := newProgramFixture(t)
			cases := startFailures(t, f.Dir)
			var call *tools.ToolInvocationOut
			f.Configure = func(tc *tools.ToolContext) {
				call = &tools.ToolInvocationOut{}
				tc.Effects.Out = call
			}
			for _, name := range slices.Sorted(maps.Keys(cases)) {
				want := cases[name]
				source := "empty=\n" + fmt.Sprintf(startPlaces[place], want.word)
				out, err := f.call(t, t.Context(), source)
				testutil.FailErr(t, name, err)
				got := decodeOutcome(t, out)
				said, after := "bash: "+want.tried+": "+want.reason+"\n", fmt.Sprintf("after %d\n", want.status)
				if place == "job" {
					said = ""
				}
				if got.Stdout != after || got.Stderr != said || got.Refusal != nil {
					t.Errorf("%s: %s\nprinted %q and %q with refusal %v; want %q and %q", name, source, got.Stdout, got.Stderr, got.Refusal, after, said)
				}
				switch {
				case len(want.unset) == 0 && len(got.NotStarted) == 0:
				case len(got.NotStarted) != 1 || got.NotStarted[0].Program != want.tried || !slices.Equal(got.NotStarted[0].Unset, want.unset):
					t.Errorf("%s: result names %+v, want %q with %v unset", name, got.NotStarted, want.tried, want.unset)
				}
				if !current {
					continue
				}
				reference := exec.Command(bash, "-c", source)
				reference.Dir, reference.Env = f.Dir, append(os.Environ(), "LC_ALL=C", "PWD="+f.Dir)
				var stdout, stderr strings.Builder
				reference.Stdout, reference.Stderr = &stdout, &stderr
				testutil.FailErr(t, "run "+name+" in bash", reference.Run())
				heard := bashPosition.ReplaceAllString(stderr.String(), "bash: ")
				if name == "no program format" {
					heard = strings.Replace(heard, "cannot execute binary file: ", "", 1)
				}
				if stdout.String() != after || place != "job" && heard != said {
					t.Errorf("%s: bash printed %q and %q; want %q and %q", name, stdout.String(), heard, after, said)
				}
			}
		})
	}
}

// When the command may not read the script (outside its boundary or closed by a
// path rule), startFailure uses the guarded open and reveals nothing from the
// script's shebang line.
func TestStartFailureDoesNotRevealInterpreterOfUnreadableScript(t *testing.T) {
	t.Run("outside boundary", func(t *testing.T) {
		f := newProgramFixture(t)
		outside := t.TempDir()
		script := filepath.Join(outside, "secret-script")
		testutil.FailErr(t, "write outside script", os.WriteFile(script, []byte("#!/secret-outside-interpreter\n"), 0o755))

		out, err := f.call(t, t.Context(), fmt.Sprintf("%q\necho \"after $?\"", script))
		testutil.FailErr(t, "call outside script", err)
		got := decodeOutcome(t, out)
		if strings.Contains(got.Stderr, "secret-outside-interpreter") || strings.Contains(got.Stderr, "bad interpreter") {
			t.Fatalf("stderr leaked interpreter from outside script: %q", got.Stderr)
		}
		if got.Stdout != "after 127\n" && got.Stdout != "after 126\n" {
			t.Fatalf("unexpected stdout: %q (stderr=%q)", got.Stdout, got.Stderr)
		}
	})

	t.Run("closed by path rule", func(t *testing.T) {
		f := newProgramFixture(t)
		script := filepath.Join(f.Dir, "ruled-script")
		testutil.FailErr(t, "write ruled script", os.WriteFile(script, []byte("#!/secret-ruled-interpreter\n"), 0o755))
		f.Runtime.Executor.Boundary.SetPathRulesSource(func(context.Context, hitl.ActionScope) []pathrule.Rule {
			return []pathrule.Rule{{Below: f.Dir, Pattern: "ruled-script", Named: "ruled-script"}}
		})

		out, err := f.call(t, t.Context(), "./ruled-script\necho \"after $?\"")
		testutil.FailErr(t, "call ruled script", err)
		got := decodeOutcome(t, out)
		if strings.Contains(got.Stderr, "secret-ruled-interpreter") || strings.Contains(got.Stderr, "bad interpreter") {
			t.Fatalf("stderr leaked interpreter from ruled script: %q", got.Stderr)
		}
		if got.Stdout != "after 127\n" && got.Stdout != "after 126\n" {
			t.Fatalf("unexpected stdout: %q (stderr=%q)", got.Stdout, got.Stderr)
		}
	})
}
