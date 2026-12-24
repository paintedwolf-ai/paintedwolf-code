package mutation

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
)

const everyPermissionMode = 0o7777

// permissionModeForm is one command form that takes a permission mode.
type permissionModeForm struct {
	words  func(mode, target string) []string
	refuse []policycode.Code
	// exists puts a file at the target before each run.
	exists bool
}

// permissionModeForms covers every form the command catalog declares.
var permissionModeForms = map[string]permissionModeForm{
	"chmod MODE": {
		words:  func(mode, target string) []string { return []string{"chmod", mode, target} },
		refuse: []policycode.Code{policycode.ChmodModeDenied, policycode.ChmodSpecialBitDenied}, exists: true,
	},
	"mkdir -m": {
		words:  func(mode, target string) []string { return []string{"mkdir", "-m", mode, target} },
		refuse: []policycode.Code{policycode.MkdirModeDenied},
	},
}

// declaredPermissionModeForms names the mutation commands' forms that take a
// mode, as an option value or as an operand.
func declaredPermissionModeForms(t *testing.T) []string {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	optionValue := regexp.MustCompile(`\[-[^\]]*\]`)
	var forms []string
	for _, command := range catalog.Commands {
		if command.Family != "mutation" {
			continue
		}
		for _, form := range command.Forms {
			if form.ValueRole == "mode" {
				forms = append(forms, command.Name+" "+form.Spellings[0])
			}
		}
		for _, word := range strings.Fields(optionValue.ReplaceAllString(command.Argv, "")) {
			if word == "MODE" {
				forms = append(forms, command.Name+" MODE")
			}
		}
	}
	return forms
}

// Every command that takes a permission mode accepts the same modes: exactly
// those its refusal names. A refused mode changes nothing.
func TestEveryCommandAcceptsExactlyTheListedPermissionModes(t *testing.T) {
	declared := declaredPermissionModeForms(t)
	if len(declared) != len(permissionModeForms) {
		t.Fatalf("catalog declares %v, covered %d", declared, len(permissionModeForms))
	}
	for _, name := range declared {
		form, ok := permissionModeForms[name]
		if !ok {
			t.Fatalf("no coverage for the permission mode of %q", name)
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			listed := listedPermissionModes(t, h)
			for mode := 0; mode <= everyPermissionMode; mode++ {
				target := fmt.Sprintf("target-%04o", mode)
				if form.exists {
					testutil.FailErr(t, "seed target", os.WriteFile(h.path(target), []byte("x"), 0o600))
				}
				res := h.run("", form.words(fmt.Sprintf("%03o", mode), target)...)
				if !listed[fs.FileMode(mode)] {
					requirePermissionModeRefused(t, h, form, target, mode, res)
					continue
				}
				if res.err != nil || res.result.Status != 0 {
					t.Fatalf("listed mode %04o refused: %v %q", mode, res.err, res.stderr)
				}
				info, err := os.Stat(h.path(target))
				testutil.FailErr(t, "stat target", err)
				if got := info.Mode().Perm(); got&^fs.FileMode(mode) != 0 || (form.exists && got != fs.FileMode(mode)) {
					t.Fatalf("mode %04o left %04o", mode, got)
				}
			}
		})
	}
}

func requirePermissionModeRefused(t *testing.T, h *harness, form permissionModeForm, target string, mode int, res run) {
	t.Helper()
	reject := toolrejection.AsToolReject(res.err)
	if reject == nil {
		t.Fatalf("mode %04o: err = %v status = %d", mode, res.err, res.result.Status)
	}
	known := false
	for _, code := range form.refuse {
		known = known || reject.Code == code
	}
	if !known {
		t.Fatalf("mode %04o refused with %s", mode, reject.Code)
	}
	if !form.exists {
		if !h.absent(target) {
			t.Fatalf("refused mode %04o created its target", mode)
		}
		return
	}
	info, err := os.Stat(h.path(target))
	testutil.FailErr(t, "stat target", err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("refused mode %04o changed the target to %v", mode, info.Mode())
	}
}

// listedPermissionModes reads the allowed modes a refusal offers the agent.
func listedPermissionModes(t *testing.T, h *harness) map[fs.FileMode]bool {
	t.Helper()
	reject := toolrejection.AsToolReject(h.run("", "mkdir", "-m", "777", "never").err)
	if reject == nil {
		t.Fatal("a world-writable directory was not refused")
	}
	names, _ := reject.Data["chmod_allowed_modes"].([]string)
	listed := map[fs.FileMode]bool{}
	for _, name := range names {
		mode, err := strconv.ParseUint(name, 8, 32)
		testutil.FailErr(t, "parse listed mode", err)
		listed[fs.FileMode(mode)] = true
	}
	if len(listed) == 0 {
		t.Fatalf("refusal offers no modes: %+v", reject.Data)
	}
	return listed
}

// A patch names a mode too. Whatever it names, the file it creates ends with
// a listed one.
func TestAPatchCreatesFilesOnlyWithListedPermissionModes(t *testing.T) {
	h := newHarness(t, nil)
	listed := listedPermissionModes(t, h)
	published := map[string]bool{}
	for mode := 0; mode <= everyPermissionMode; mode++ {
		name := fmt.Sprintf("created-%04o", mode)
		diff := fmt.Sprintf("diff --git a/%[1]s b/%[1]s\nnew file mode 10%04[2]o\n--- /dev/null\n+++ b/%[1]s\n@@ -0,0 +1 @@\n+x\n", name, mode)
		parsed, err := patchapply.Parse([]byte(diff))
		testutil.FailErr(t, "parse patch", err)
		// Sections that ask for the same change publish alike.
		change := parsed.Files[0].ModeChange()
		if published[change] {
			continue
		}
		published[change] = true
		res := h.run(diff, "patch", "-p1")
		if res.err != nil || res.result.Status != 0 {
			t.Fatalf("patch mode %04o: %v %q", mode, res.err, res.stderr)
		}
		info, err := os.Stat(h.path(name))
		testutil.FailErr(t, "stat created file", err)
		if !listed[info.Mode().Perm()] {
			t.Fatalf("patch mode %04o created %v", mode, info.Mode())
		}
	}
}

// A copy keeps its source's permissions but never the bits that make a program run as another user.
func TestACopyLeavesTheSpecialPermissionBitsBehind(t *testing.T) {
	const special = fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	for _, options := range [][]string{nil, {"-p"}, {"-r"}, {"-a"}} {
		for _, overwrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("cp %s overwrite=%t", strings.Join(options, " "), overwrite), func(t *testing.T) {
				h := newHarness(t, nil)
				testutil.FailErr(t, "create source", os.Mkdir(h.path("dir"), 0o755))
				testutil.FailErr(t, "write source", os.WriteFile(h.path("dir/program"), []byte("x"), 0o755))
				if overwrite {
					testutil.FailErr(t, "write target", os.WriteFile(h.path("copy"), []byte("old"), 0o644))
					testutil.FailErr(t, "mark target", os.Chmod(h.path("copy"), 0o755|special))
				}
				for _, name := range []string{"dir/program", "dir"} {
					testutil.FailErr(t, "mark source", os.Chmod(h.path(name), 0o755|special))
					if info, err := os.Stat(h.path(name)); err != nil || info.Mode()&fs.ModeSetuid == 0 {
						t.Fatalf("the source holds no special bit: %v %v", info, err)
					}
				}
				copies := []string{"copy"}
				runs := [][]string{{"dir/program", "copy"}}
				if len(options) > 0 && options[0] != "-p" {
					runs = append(runs, []string{"dir", "tree"})
					copies = append(copies, "tree", "tree/program")
				}
				for _, operands := range runs {
					res := h.run("", append(append([]string{"cp"}, options...), operands...)...)
					if res.err != nil || res.result.Status != 0 {
						t.Fatalf("cp %v: %v %q", operands, res.err, res.stderr)
					}
				}
				for _, name := range copies {
					info, err := os.Stat(h.path(name))
					testutil.FailErr(t, "stat copy", err)
					if info.Mode()&special != 0 {
						t.Fatalf("%s carries %v", name, info.Mode())
					}
				}
			})
		}
	}
}
