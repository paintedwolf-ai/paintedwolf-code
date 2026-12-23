package confine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// ruledProgram is a real shell started under a rule. Every line it may not run
// must work without the rule, or the refusal would prove nothing.
type ruledProgram struct {
	name  string
	rules confine.WriteRules
	// granted are approved files and trees writable folders, both relative.
	granted, trees []string
	refused        []string
	works          []string
}

var ruledPrograms = []ruledProgram{
	{
		name:  "no write at all",
		rules: confine.WriteRules{Folders: "tool_is_write"},
		// Authority given before the rule opens nothing inside the folder.
		granted: []string{"src/gen/b.ts"}, trees: []string{"docs"},
		refused: []string{
			"echo x > src/main.go", "echo x > new.txt", "mkdir made", "rm src/main.go", "echo x > src/gen/b.ts", "echo x > docs/a.md",
			"echo x > .git/config", "chmod 640 src/main.go",
		},
		works: []string{"cat src/main.go", `echo x > "$SCRATCH/kept"`},
	},
	{
		name:  "files by name",
		rules: confine.WriteRules{Refused: []string{"*.gen.ts"}},
		refused: []string{
			"echo x > src/gen/a.gen.ts", "echo x >> src/gen/a.gen.ts", "echo x > src/new.gen.ts", "rm src/gen/a.gen.ts",
			"mv src/gen/a.gen.ts src/gen/a.ts", "mv src/main.go src/main.gen.ts", "ln src/gen/a.gen.ts src/alias.ts",
			"ln src/main.go src/main.gen.ts", "ln -s main.go src/link.gen.ts", "chmod 640 src/gen/a.gen.ts",
			"ln -s gen/a.gen.ts src/through && echo x > src/through", "cp src/main.go src/gen/a.gen.ts",
		},
		works: []string{
			"echo x > src/main.go", "echo x > src/gen/b.ts", "mv src/gen src/moved && echo x > src/moved/b.ts",
			"echo x > .git/index.gen.ts", "cat src/gen/a.gen.ts",
		},
	},
	{
		name:  "a folder from the attached folder",
		rules: confine.WriteRules{Refused: []string{"gen/**"}},
		refused: []string{
			"echo x > gen/old.txt", "echo x > gen/new.txt", "mkdir gen/deep", "mv gen elsewhere", "touch gen/old.txt",
		},
		works: []string{"echo x > src/gen/a.gen.ts", "echo x > gen.txt"},
	},
	{
		name:  "a folder that does not exist yet",
		rules: confine.WriteRules{Refused: []string{"out/**"}},
		refused: []string{
			"mkdir staged && echo x > staged/a && mv staged out", "ln -s src out",
			"ln -s src link && mv link out", "mkdir out && echo x > out/a",
		},
		works: []string{"mkdir staged2 && echo x > staged2/a && mv staged2 staged3", "echo x > src/out"},
	},
	{
		name:  "a pattern with an open folder",
		rules: confine.WriteRules{Refused: []string{"packages/*/dist/*.js"}},
		refused: []string{
			"echo x > packages/one/dist/a.js", "echo x > packages/one/dist/b.js", "mv packages/one/dist packages/one/out",
		},
		works: []string{"echo x > packages/notes.md", "echo x > packages/one/index.js", "echo x > packages/one/dist/a.css"},
	},
	{
		name:    "one approved file",
		rules:   confine.WriteRules{Reviewed: []string{"*.gen.ts"}},
		granted: []string{"src/gen/a.gen.ts", "src/new.gen.ts"},
		refused: []string{"echo x > src/other.gen.ts", "mv src/main.go src/gen/c.gen.ts"},
		works:   []string{"echo x > src/gen/a.gen.ts", "echo x > src/new.gen.ts", "echo x > src/main.go"},
	},
	{
		name:    "an approval under a refusing rule",
		rules:   confine.WriteRules{Reviewed: []string{"*.ts"}, Refused: []string{"*.gen.ts"}},
		granted: []string{"src/gen/a.gen.ts", "src/gen/b.ts"},
		refused: []string{"echo x > src/gen/a.gen.ts", "echo x > src/c.ts"},
		works:   []string{"echo x > src/gen/b.ts"},
	},
	{
		name:  "characters of more than one byte",
		rules: confine.WriteRules{Refused: []string{"?.ts", "[à-ü]b.ts", "[^a]c.ts", "né*.txt"}},
		refused: []string{
			"echo x > a.ts", "echo x > é.ts", "echo x > éb.ts", "echo x > éc.ts", "echo x > néw.txt",
		},
		works: []string{"echo x > éé.ts", "echo x > ab.ts", "echo x > ac.ts"},
	},
	{
		// No portable expression states this pattern, so the folder is held.
		name:    "a pattern the system cannot express",
		rules:   confine.WriteRules{Refused: []string{`[^\]].ts`}},
		refused: []string{"echo x > a.ts", "echo x > src/main.go"},
		works:   []string{"cat src/main.go"},
	},
	{
		name:    "a private file of Git by name",
		rules:   confine.WriteRules{Refused: []string{"**/.git/config"}},
		refused: []string{"echo x > .git/config"},
		works:   []string{"echo x > .git/HEAD"},
	},
}

func ruledFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, file := range []string{
		"src/main.go", "src/gen/a.gen.ts", "src/gen/b.ts", "gen/old.txt", "docs/a.md", ".git/config", ".git/HEAD",
		"packages/one/dist/a.js", "packages/one/dist/a.css",
	} {
		writeFixtureFile(t, filepath.Join(root, file))
	}
	return root
}

// runRuled runs each line in its own fresh folder and reports whether it worked.
func runRuled(t *testing.T, helper string, program ruledProgram, rules confine.WriteRules, line string) (bool, string) {
	t.Helper()
	root, scratch := ruledFixture(t), t.TempDir()
	c := confine.Confinement{
		Roots: []string{root}, Workspaces: confine.WorkspaceRoots{SessionScratch: scratch}, WriteRules: rules,
	}
	for _, file := range program.granted {
		c.GrantedPaths.WriteFiles = append(c.GrantedPaths.WriteFiles, filepath.Join(root, file))
	}
	for _, tree := range program.trees {
		c.GrantedWriteRoots = append(c.GrantedWriteRoots, filepath.Join(root, tree))
	}
	out, stderr := startedIn(t, helper, root, c, `SCRATCH=$1; if ( eval "$2" ) >/dev/null; then echo worked; else echo failed; fi`, scratch, line)
	return strings.TrimSpace(out) == "worked", stderr
}

// startedIn runs a shell script in dir through the handoff every prepared
// launch takes, which hands the program its working directory.
func startedIn(t *testing.T, helper, dir string, c confine.Confinement, script string, args ...string) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	limits, err := confine.NativeVectorLimits()
	testutil.FailErr(t, "read launch limits", err)
	inputs, err := confine.CaptureProcessInputs(ctx, "/bin/sh", confine.NativeLaunchPaths(dir), limits)
	testutil.FailErr(t, "capture launch inputs", err)
	defer func() { _ = inputs.Close() }()
	argv := append([]string{"-c", script, "sh"}, args...)
	c.Roots = liveBoundaryRoots(c.Roots...)
	cmd, cleanup, err := confinetest.Command(ctx, helper, "/bin/sh", argv, c)
	testutil.FailErr(t, "build confined command", err)
	defer cleanup()
	release, err := confine.BindProcessInputs(ctx, cmd, inputs, "/bin/sh", "/bin/sh", argv, os.Environ(), func(context.Context) error { return nil })
	testutil.FailErr(t, "bind launch inputs", err)
	defer release()
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	testutil.FailErr(t, "start "+script, cmd.Start())
	confirmed := confine.ConfirmProcessLaunch(ctx, cmd)
	if err := errors.Join(confirmed, cmd.Wait()); err != nil {
		t.Fatalf("%v: the shell did not run: %v: %s", args, err, errs.String())
	}
	return out.String(), errs.String()
}

// A program the host only starts keeps every file rule, for files that exist
// and files that do not, and changes the rest of the folder as before.
func TestStartedProgramKeepsWriteRules(t *testing.T) {
	helper := requireLiveBoundary(t)
	for _, program := range ruledPrograms {
		t.Run(program.name, func(t *testing.T) {
			for _, line := range program.refused {
				if worked, _ := runRuled(t, helper, program, program.rules, line); worked {
					t.Errorf("%q worked under the rule", line)
				}
				if worked, stderr := runRuled(t, helper, program, confine.WriteRules{}, line); !worked {
					t.Errorf("%q fails without the rule: %s", line, stderr)
				}
			}
			for _, line := range program.works {
				if worked, stderr := runRuled(t, helper, program, program.rules, line); !worked {
					t.Errorf("%q failed: %s", line, stderr)
				}
			}
		})
	}
}

// Each attached folder is held, and a file moved between them stays in reach.
func TestWriteRulesHoldInEveryAttachedFolder(t *testing.T) {
	helper := requireLiveBoundary(t)
	first, second := ruledFixture(t), ruledFixture(t)
	run := func(rules confine.WriteRules, line string) bool {
		c := confine.Confinement{Roots: []string{first, second}, WriteRules: rules}
		_, out, _ := confinedStdout(t, helper, c, "/bin/sh", "-c", `( eval "$3" ) >/dev/null && echo worked`, "sh", first, second, line)
		return strings.TrimSpace(out) == "worked"
	}
	rules := confine.WriteRules{Refused: []string{"gen/**"}}
	for _, line := range []string{
		`echo x > "$1/gen/old.txt"`, `echo x > "$2/gen/old.txt"`, `mv "$1/gen/old.txt" "$2/old.txt"`, `mv "$1/src/main.go" "$2/gen/main.go"`,
	} {
		if run(rules, line) {
			t.Errorf("%s worked under the rule", line)
		}
	}
	for _, line := range []string{`echo x > "$1/src/main.go"`, `mv "$1/src/main.go" "$2/src/moved.go"`} {
		if !run(rules, line) {
			t.Errorf("%s failed", line)
		}
	}
	if !run(confine.WriteRules{}, `mv "$1/gen/old.txt" "$2/old.txt"`) {
		t.Error("the move fails without the rule")
	}
}

// A managed work folder lies in the host's own tree, which the host reopens
// for its programs. The rule still holds there.
func TestWriteRulesHoldInManagedWorkFolder(t *testing.T) {
	helper := requireLiveBoundary(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	control := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", control)
	root := filepath.Join(enginepaths.WorkerBranchesRootUnder(control), "one")
	writeFixtureFile(t, filepath.Join(root, "a.gen.ts"))
	testutil.FailErr(t, "create work folder", os.MkdirAll(root, 0o700))
	for _, rules := range []confine.WriteRules{{Reviewed: []string{"*.gen.ts"}}, {Refused: []string{"*.gen.ts"}}} {
		c := confine.Confinement{Roots: []string{root}, WriteRules: rules}
		if code, out := confinedRun(t, helper, c, "/bin/sh", "-c", `echo x > "$1/a.gen.ts"`, "sh", root); code == 0 {
			t.Errorf("%+v: the ruled file was written: %s", rules, out)
		}
		if code, out := confinedRun(t, helper, c, "/bin/sh", "-c", `echo x > "$1/a.ts"`, "sh", root); code != 0 {
			t.Errorf("%+v: an ordinary file was refused: %s", rules, out)
		}
	}
}
