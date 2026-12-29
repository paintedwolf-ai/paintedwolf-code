package toolhost

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
)

func setupMultiFolderReusableFixture(t *testing.T) (f *programtest.Fixture, apiDir, otherDir string, folders map[string]string) {
	t.Helper()
	f = newOutputDeliveryFixture(t)
	apiDir = fspath.CanonicalPath(t.TempDir())
	otherDir = fspath.CanonicalPath(t.TempDir())
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Source.Roots = []projectroot.RootRef{
			{ID: "app", Label: "app", Variable: "app", Path: f.Dir, IsPrimary: true},
			{ID: "api", Label: "api", Variable: "api", Path: apiDir},
			{ID: "other", Label: "other", Variable: "other", Path: otherDir},
		}
		tc.Source.ActiveRootID = "app"
	}
	folders = map[string]string{
		"app":     f.Dir,
		"api":     apiDir,
		"other":   otherDir,
		"scratch": f.ScratchDir,
		"output":  f.OutputDir,
	}
	return f, apiDir, otherDir, folders
}

func runCommandWithCwd(t *testing.T, f *programtest.Fixture, cmd, cwd string) string {
	t.Helper()
	args := map[string]any{"command": cmd}
	if cwd != "" {
		args["cwd"] = cwd
	}
	raw, err := f.Invoke(t, t.Context(), "command", args, func(ctx context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Run(ctx, "command", a, tc)
	})
	testutil.FailErr(t, "run command "+cmd, err)
	return raw
}

// FP03 acceptance case 1:
// Take a host-built replacement program from toolreach that targets scratch and
// another folder (including a relative part with spaces, $, ", \, and backticks),
// and run it unchanged from another folder — both natively and through an
// external interpreter.
func TestFP03ToolreachReplacementProgramRunsUnchangedFromAnotherFolder(t *testing.T) {
	f, apiDir, _, folders := setupMultiFolderReusableFixture(t)

	scratchSub := filepath.Join(f.ScratchDir, "dir space")
	testutil.FailErr(t, "mkdir scratch sub", os.MkdirAll(scratchSub, 0o700))
	scratchFile := filepath.Join(scratchSub, `my $file "q" \ `+"`tick`"+`.txt`)
	testutil.FailErr(t, "write scratch file", os.WriteFile(scratchFile, []byte("from-scratch\n"), 0o600))

	apiSub := filepath.Join(apiDir, "sub dir")
	testutil.FailErr(t, "mkdir api sub", os.MkdirAll(apiSub, 0o700))
	apiFile := filepath.Join(apiSub, `doc $val "x" \ `+"`y`"+`.txt`)
	testutil.FailErr(t, "write api file", os.WriteFile(apiFile, []byte("from-api\n"), 0o600))

	// Native replacement program built by toolreach (only path operand indices formatted).
	nativeProg := toolreach.QuoteProgramPaths([]string{"cat", scratchFile, apiFile}, []int{1, 2}, folders)
	if strings.Contains(nativeProg, "@") {
		t.Fatalf("native replacement program contains @ address: %s", nativeProg)
	}
	if !strings.Contains(nativeProg, `"$scratch/`) || !strings.Contains(nativeProg, `"$api/`) {
		t.Fatalf("native replacement program missing $scratch/$api words: %s", nativeProg)
	}
	nativeOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, nativeProg, "$other"))
	if nativeOut.Status != 0 || nativeOut.Stdout != "from-scratch\nfrom-api\n" {
		t.Fatalf("native replacement from $other = status %d stdout %q stderr %q", nativeOut.Status, nativeOut.Stdout, nativeOut.Stderr)
	}

	// External interpreter program built by toolreach.
	extProg := toolreach.QuoteProgramPaths([]string{"sh", "-c", `cat "$1" "$2"`, "_", scratchFile, apiFile}, []int{4, 5}, folders)
	if strings.Contains(extProg, "@") {
		t.Fatalf("external replacement program contains @ address: %s", extProg)
	}
	if !strings.Contains(extProg, `"$scratch/`) || !strings.Contains(extProg, `"$api/`) {
		t.Fatalf("external replacement program missing $scratch/$api words: %s", extProg)
	}
	extOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, extProg, "$other"))
	if extOut.Status != 0 || extOut.Stdout != "from-scratch\nfrom-api\n" {
		t.Fatalf("external replacement from $other = status %d stdout %q stderr %q", extOut.Status, extOut.Stdout, extOut.Stderr)
	}

	// Symlink inside attached folder: readlink on the suggested word must observe
	// the symlink entry itself, not its referent.
	linkTarget := filepath.Join(apiDir, "real-target.txt")
	testutil.FailErr(t, "write link target", os.WriteFile(linkTarget, []byte("target\n"), 0o600))
	linkPath := filepath.Join(apiDir, "entry-link")
	testutil.FailErr(t, "create symlink", os.Symlink("real-target.txt", linkPath))
	readlinkProg := toolreach.QuoteProgramPaths([]string{"readlink", linkPath}, []int{1}, folders)
	if readlinkProg != `readlink "$api/entry-link"` {
		t.Fatalf("readlink program = %q, want %q", readlinkProg, `readlink "$api/entry-link"`)
	}
	readlinkOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, readlinkProg, "$other"))
	if readlinkOut.Status != 0 || strings.TrimSpace(readlinkOut.Stdout) != "real-target.txt" {
		t.Fatalf("readlink from $other = status %d stdout %q stderr %q", readlinkOut.Status, readlinkOut.Stdout, readlinkOut.Stderr)
	}

	// Symlink with link/../x across two distinguishable read-only fixtures:
	// <api>/x has "root-fixture", while <api>/nested/x has "nested-fixture" and
	// <api>/dirlink -> nested/deep, so <api>/dirlink/../x MUST read "nested-fixture"
	// (NOT "root-fixture", which filepath.Clean would wrongly collapse to).
	testutil.FailErr(t, "mkdir nested/deep", os.MkdirAll(filepath.Join(apiDir, "nested", "deep"), 0o700))
	testutil.FailErr(t, "write root fixture", os.WriteFile(filepath.Join(apiDir, "x"), []byte("root-fixture\n"), 0o444))
	testutil.FailErr(t, "write nested fixture", os.WriteFile(filepath.Join(apiDir, "nested", "x"), []byte("nested-fixture\n"), 0o444))
	testutil.FailErr(t, "create dirlink", os.Symlink(filepath.Join("nested", "deep"), filepath.Join(apiDir, "dirlink")))

	dotdotPath := apiDir + "/dirlink/../x"
	dotdotProg := toolreach.QuoteProgramPaths([]string{"sh", "-c", `cat "$1"`, "_", dotdotPath}, []int{4}, folders)
	if !strings.HasSuffix(dotdotProg, ` "$api/dirlink/../x"`) {
		t.Fatalf("dotdot program = %q, want suffix %q", dotdotProg, ` "$api/dirlink/../x"`)
	}
	dotdotOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, dotdotProg, "$other"))
	if dotdotOut.Status != 0 || dotdotOut.Stdout != "nested-fixture\n" {
		t.Fatalf("external cat link/../x from $other = status %d stdout %q want %q stderr %q", dotdotOut.Status, dotdotOut.Stdout, "nested-fixture\n", dotdotOut.Stderr)
	}

	// Terminal /. on symlinked directory preserves /. verbatim.
	dotPath := apiDir + "/dirlink/."
	dotProg := toolreach.QuoteProgramPaths([]string{"ls", "-d", dotPath}, []int{2}, folders)
	if dotProg != `ls -d "$api/dirlink/."` {
		t.Fatalf("terminal /. program = %q, want %q", dotProg, `ls -d "$api/dirlink/."`)
	}
	dotOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, dotProg, "$other"))
	if dotOut.Status != 0 {
		t.Fatalf("ls -d dirlink/. from $other = status %d stdout %q stderr %q", dotOut.Status, dotOut.Stdout, dotOut.Stderr)
	}

	// Literal argument to printf survives QuoteProgram round trip even when it looks like an address.
	printfProg := toolreach.QuoteProgram([]string{"printf", "%s\n", "$output/prog.stdout", "@output/prog.stdout", apiFile})
	printfOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, printfProg, "$other"))
	wantPrintf := "$output/prog.stdout\n@output/prog.stdout\n" + apiFile + "\n"
	if printfOut.Status != 0 || printfOut.Stdout != wantPrintf {
		t.Fatalf("printf round trip = status %d stdout %q want %q stderr %q", printfOut.Status, printfOut.Stdout, wantPrintf, printfOut.Stderr)
	}
}

// FP03 acceptance case 2:
// Read a saved output copy named in a command result from a later command
// running in another folder using the exact printed word unchanged.
func TestFP03SavedOutputWordOpensFromAnotherFolder(t *testing.T) {
	f, _, _, _ := setupMultiFolderReusableFixture(t)
	prevCtx := f.Context
	f.Context = func(dir string, tc *tools.ToolContext) {
		prevCtx(dir, tc)
		tc.Host.ModelContextWindow = 16000 // 12 KiB inline budget
	}

	var b strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&b, "line-%04d: the quick brown fox jumps over the lazy dog\n", i)
	}
	testutil.FailErr(t, "write big.txt", os.WriteFile(filepath.Join(f.Dir, "big.txt"), []byte(b.String()), 0o600))

	out := decodeProgramOutcome(t, runCommandWithCwd(t, f, "cat big.txt", ""))
	if !out.Truncated || len(out.Outputs) != 1 {
		t.Fatalf("expected truncated output, got %+v", out)
	}
	win := out.Outputs[0]
	if !strings.HasPrefix(win.OutputPath, "$output/") || strings.Contains(win.OutputPath, "@output/") {
		t.Fatalf("output path = %q, want $output/... without @output/", win.OutputPath)
	}
	if !strings.Contains(out.Stdout, "full output: "+win.OutputPath) {
		t.Fatalf("notice missing printed word %q:\n%s", win.OutputPath, out.Stdout)
	}

	// Run the exact sed command printed in the notice unchanged from $api.
	re := regexp.MustCompile(`\(sed -n '(\d+),(\d+)p' ("\$output/[^")]+")\)`)
	m := re.FindStringSubmatch(out.Stdout)
	if m == nil {
		t.Fatalf("notice missing quoted $output sed hint:\n%s", out.Stdout)
	}
	sedCmd := fmt.Sprintf("sed -n '%s,%sp' %s", m[1], m[2], m[3])
	sedOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, sedCmd, "$api"))
	wantPrefix := fmt.Sprintf("line-%04d: the quick brown fox jumps over the lazy dog\n", win.HeadEndLine+1)
	if sedOut.Status != 0 || !strings.HasPrefix(sedOut.Stdout, wantPrefix) {
		t.Fatalf("sed from $api = status %d stdout %q stderr %q", sedOut.Status, sedOut.Stdout, sedOut.Stderr)
	}

	// Also read using the printed OutputPath word with cat from $other.
	catOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, fmt.Sprintf("head -n 1 %q", win.OutputPath), "$other"))
	if catOut.Status != 0 || catOut.Stdout != "line-0001: the quick brown fox jumps over the lazy dog\n" {
		t.Fatalf("head from $other = status %d stdout %q stderr %q", catOut.Status, catOut.Stdout, catOut.Stderr)
	}
}

// FP03 acceptance case 3:
// Write a config file that names another folder by variable three ways:
// <<EOF, <<'EOF', and <<"EOF". Give the first to an external program and verify
// the two quoted-delimiter files hold the literal bytes $api unchanged.
func TestFP03HeredocConfigExpansionAndQuotedDelimiters(t *testing.T) {
	f, apiDir, _, _ := setupMultiFolderReusableFixture(t)

	fixturePath := filepath.Join(apiDir, "fixture.txt")
	testutil.FailErr(t, "write fixture", os.WriteFile(fixturePath, []byte("api-fixture-payload\n"), 0o600))

	script := strings.Join([]string{
		`cat <<EOF > "$scratch/unquoted.cfg"`,
		`$api/fixture.txt`,
		`EOF`,
		`cat <<'EOF' > "$scratch/single.cfg"`,
		`$api/fixture.txt`,
		`EOF`,
		`cat <<"EOF" > "$scratch/double.cfg"`,
		`$api/fixture.txt`,
		`EOF`,
	}, "\n")
	writeOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, script, ""))
	if writeOut.Status != 0 {
		t.Fatalf("heredoc write status=%d stderr=%q", writeOut.Status, writeOut.Stderr)
	}

	unquotedBytes, err := os.ReadFile(filepath.Join(f.ScratchDir, "unquoted.cfg"))
	testutil.FailErr(t, "read unquoted.cfg", err)
	wantExpanded := filepath.Join(apiDir, "fixture.txt") + "\n"
	if string(unquotedBytes) != wantExpanded {
		t.Fatalf("unquoted.cfg = %q, want %q", string(unquotedBytes), wantExpanded)
	}

	for _, name := range []string{"single.cfg", "double.cfg"} {
		got, err := os.ReadFile(filepath.Join(f.ScratchDir, name))
		testutil.FailErr(t, "read "+name, err)
		if string(got) != "$api/fixture.txt\n" {
			t.Fatalf("%s = %q, want literal %q", name, string(got), "$api/fixture.txt\n")
		}
	}

	// Give the unquoted heredoc config to an external program and verify it
	// reads the fixture under ordinary confinement.
	extOut := decodeProgramOutcome(t, runCommandWithCwd(t, f, `sh -c 'cat "$(cat "$1")"' _ "$scratch/unquoted.cfg"`, "$other"))
	if extOut.Status != 0 || extOut.Stdout != "api-fixture-payload\n" {
		t.Fatalf("external read via unquoted.cfg = status %d stdout %q stderr %q", extOut.Status, extOut.Stdout, extOut.Stderr)
	}
}

func TestPatchSelectsBasenameOnlyForKnownMissingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, parent string
		fallback     bool
	}{
		{"database", "@db", false},
		{"refused", ".paintedwolf/recovery", false},
		{"concealed", ".paintedwolf", false},
		{"unreadable", strings.Repeat("x", 300), false},
		{"outside", "outside", false},
		{"absent", "missing", true},
		{"ordinary file", "other.txt", true},
	} {
		for _, args := range []string{"", "-d sub", "-p0", "-d sub -p0"} {
			t.Run(tc.name+"/"+args, func(t *testing.T) {
				checkPatchSelection(t, args, tc.parent, tc.fallback && !strings.Contains(args, "-p0"))
			})
		}
	}
	for _, args := range []string{"-p1", "project.db", "-d sub -p1", "-d sub project.db"} {
		t.Run("explicit/"+args, func(t *testing.T) {
			checkPatchSelection(t, args, "@db", true)
		})
	}
}

func checkPatchSelection(t *testing.T, args, parent string, applied bool) {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"project"})
	dir := f.Dir
	if strings.HasPrefix(args, "-d sub") {
		dir = filepath.Join(dir, "sub")
		testutil.FailErr(t, "create patch directory", os.Mkdir(dir, 0o700))
	}
	dest := filepath.Join(dir, "project.db")
	testutil.FailErr(t, "create same-name file", os.WriteFile(dest, []byte("old\n"), 0o600))
	switch parent {
	case "outside":
		testutil.FailErr(t, "link outside project", os.Symlink(t.TempDir(), filepath.Join(dir, parent)))
	case "other.txt":
		testutil.FailErr(t, "create non-directory", os.WriteFile(filepath.Join(dir, parent), []byte("ordinary\n"), 0o600))
	case ".paintedwolf", ".paintedwolf/recovery":
		testutil.FailErr(t, "create recovery directory", os.MkdirAll(filepath.Join(dir, ".paintedwolf", "recovery"), 0o700))
	}
	path := parent + "/project.db"
	script := "patch " + args + " <<'END'\n--- " + path + "\n+++ " + path + "\n@@ -1 +1 @@\n-old\n+new\nEND\n"
	out := callComposedProgram(t, f, script)
	got, err := os.ReadFile(dest)
	testutil.FailErr(t, "read same-name file", err)
	want := "old\n"
	if applied {
		want = "new\n"
	}
	if string(got) != want || (out.Status == 0) != applied || !applied && (out.CompletedEffects != 0 || out.UncertainEffects != 0 || strings.Contains(out.Stderr, f.Dir)) {
		t.Errorf("same-name file=%q status=%d effects=%d uncertain=%d stderr=%q refusal=%+v", got, out.Status, out.CompletedEffects, out.UncertainEffects, out.Stderr, out.Refusal)
	}
}

func TestPatchInputKeepsDatabaseAddressUnderDirectory(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"project"})
	dir := filepath.Join(f.Dir, "sub")
	label := "@" + frame.Namespace()
	testutil.FailErr(t, "create local directory", os.MkdirAll(filepath.Join(dir, label), 0o700))
	dest := filepath.Join(dir, "target")
	testutil.FailErr(t, "write local target", os.WriteFile(dest, []byte("old\n"), 0o600))
	diff := "--- target\n+++ target\n@@ -1 +1 @@\n-old\n+new\n"
	testutil.FailErr(t, "write local patch", os.WriteFile(filepath.Join(dir, label, "project.db"), []byte(diff), 0o600))
	for _, args := range []string{"-i " + label + "/project.db target", "target " + label + "/project.db"} {
		script := "patch -d sub " + args
		raw, err := f.Call(t, t.Context(), script)
		programtest.RequirePathRefusal(t, script, raw, err, policycode.CommandDatabaseOperandProtected.String())
		got, err := os.ReadFile(dest)
		testutil.FailErr(t, "check target", err)
		if string(got) != "old\n" {
			t.Fatalf("%s changed local target to %q", script, got)
		}
	}
}

func TestUncertainTargetLeavesFilesAlone(t *testing.T) {
	for _, command := range []string{"cp", "cp -n", "mv", "mv -n", "ln -sf", "git mv -f", "rmdir", "patch", "yq -i", "find -H", "find -L"} {
		for _, tc := range []struct{ name, target string }{
			{"refused", ".paintedwolf/recovery"},
			{"hidden", ".paintedwolf"},
			{"unreadable", "." + strings.Repeat("x", 300)},
			{"loop", ".loop"},
			{"managed", "@db/project.db"},
		} {
			// A literal symlink target has no command database namespace.
			if strings.HasPrefix(command, "find ") && tc.name == "managed" {
				continue
			}
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				checkUnchangedTarget(t, command, tc.target)
			})
		}
	}
	for _, command := range []string{"cp", "mv", "ln -sf", "git mv -f", "rmdir"} {
		t.Run(command+"/missing directory", func(t *testing.T) {
			checkUnchangedTarget(t, command, "missing/")
		})
		t.Run(command+"/file as directory", func(t *testing.T) {
			checkUnchangedTarget(t, command, "dest/")
		})
	}
	t.Run("find/dangling", func(t *testing.T) {
		f := newComposedProgramFixture(t)
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(f.Dir, "folder"), 0o700))
		testutil.FailErr(t, "create dangling link", os.Symlink("missing", filepath.Join(f.Dir, "folder", "entry")))
		out := callComposedProgram(t, f, "find -L folder -type l -exec touch marker \\;")
		if _, err := os.Stat(filepath.Join(f.Dir, "marker")); err != nil || out.Status != 0 {
			t.Fatalf("dangling link did not run action: %v status=%d stderr=%q", err, out.Status, out.Stderr)
		}
	})
	t.Run("rmdir/link as directory", func(t *testing.T) {
		checkUnchangedTarget(t, "rmdir", "alias/")
	})
}

func checkUnchangedTarget(t *testing.T, command, target string) {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"project"})
	for name, data := range map[string]string{"source": "new\n", "dest": "old\n", "input.yaml": "answer: 42\nother: keep\n"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte(data), 0o600))
	}
	if command == "git mv -f" {
		gittest.InitCommit(t, f.Dir, "Initial files")
	}
	testutil.FailErr(t, "create recovery directory", os.MkdirAll(filepath.Join(f.Dir, ".paintedwolf", "recovery"), 0o700))
	testutil.FailErr(t, "create directory", os.Mkdir(filepath.Join(f.Dir, "folder"), 0o700))
	testutil.FailErr(t, "link to directory", os.Symlink("folder", filepath.Join(f.Dir, "alias")))
	testutil.FailErr(t, "create loop", os.Symlink(".loop", filepath.Join(f.Dir, ".loop")))
	script := command + " source " + target
	switch command {
	case "find -L", "find -H":
		testutil.FailErr(t, "make search link", os.Symlink("../"+target, filepath.Join(f.Dir, "folder", "entry")))
		start := "folder"
		if command == "find -H" {
			start = "folder/entry"
		}
		script = command + " " + start + " -type l -exec touch marker \\; -delete"
	case "rmdir":
		script = command + " " + target
	case "patch":
		path := target + "/dest"
		script = "patch <<'END'\n--- " + path + "\n+++ " + path + "\n@@ -1 +1 @@\n-old\n+new\nEND\n"
	case "yq -i":
		script = command + " " + target + " input.yaml"
	}
	before := targetEntries(t, f.Dir)
	out := callComposedProgram(t, f, script)
	after := targetEntries(t, f.Dir)
	if !maps.Equal(before, after) || out.Status == 0 || out.CompletedEffects != 0 {
		t.Fatalf("before=%q after=%q status=%d effects=%d stderr=%q refusal=%+v", before, after, out.Status, out.CompletedEffects, out.Stderr, out.Refusal)
	}
}

func targetEntries(t *testing.T, root string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		switch {
		case rel == ".git":
			entries[rel] = gittest.Run(t, root, "ls-files", "--stage")
			return filepath.SkipDir
		case d.IsDir():
			entries[rel] = "directory"
		case d.Type()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entries[rel] = "link " + link
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entries[rel] = "file " + string(data)
		}
		return nil
	})
	testutil.FailErr(t, "inspect entries", err)
	return entries
}
