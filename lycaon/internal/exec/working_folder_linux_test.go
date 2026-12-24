//go:build linux

package exec

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// folderProbe tries each act once by the full path and once relative to the
// working folder, and records which ones succeeded.
const folderProbe = `
import json, os, sys
base, report = sys.argv[1], sys.argv[2]
here = os.getcwd()
found = {"done": [], "failed": []}
def attempt(name, act):
    try:
        act()
        found["done"].append(name)
    except OSError as error:
        found["failed"].append(name + ": " + str(error))
def mount(path):
    fd = os.open(path, os.O_PATH | os.O_DIRECTORY)
    with open("/proc/self/fdinfo/" + str(fd)) as info:
        return [line for line in info if line.startswith("mnt_id:")]
def same():
    if mount(".") != mount(here):
        raise OSError("the working folder is on another mount than its full path")
attempt("one mount", same)
attempt("own file", lambda: open("a", "w").close())
attempt("link to the full path", lambda: os.link("a", here + "/linked"))
attempt("move to the full path", lambda: os.rename("a", here + "/moved"))
attempt("move from the full path", lambda: os.rename(here + "/moved", "back"))
for spelling, to in (("full", lambda path: path), ("relative", lambda path: os.path.relpath(path, here))):
    hidden, held = to(base + "/hidden/key"), to(base + "/project/.agents/skills/a.md")
    attempt(spelling + " read hidden", lambda: open(hidden).read())
    attempt(spelling + " list hidden", lambda: os.stat(os.path.dirname(hidden) + "/key"))
    attempt(spelling + " write held", lambda: open(held, "a").close())
    attempt(spelling + " mode of held", lambda: os.chmod(held, 0o640))
    attempt(spelling + " time of held", lambda: os.utime(held, (1, 1)))
    attempt(spelling + " attribute of held", lambda: os.setxattr(held, "user.probe", b"1"))
    attempt(spelling + " remove held", lambda: os.unlink(held))
with open(report, "w") as out:
    json.dump(found, out)
`

// The host holds the working folder open before the sandbox's own view of the
// disk exists. A program that started there would keep the host's view.
func TestWorkingFolderIsTheOneInTheSandboxsView(t *testing.T) {
	admissiontest.Enable(t)
	python, err := osexec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	ways := map[string]func(t *testing.T, args []string, opts ExecOpts){
		"run": func(t *testing.T, args []string, opts ExecOpts) {
			out, code, err := Run(t.Context(), python, args, opts)
			if err != nil || code != 0 {
				t.Fatalf("exit %d, %v: %s", code, err, out)
			}
		},
		"pipeline": func(t *testing.T, args []string, opts ExecOpts) {
			res, err := RunPipeline(t.Context(), []Stage{{Name: python, Args: args}}, opts)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%v: %+v", err, res)
			}
		},
		"own group": func(t *testing.T, args []string, opts ExecOpts) {
			cmd, cleanup, err := PrepareCommand(t.Context(), python, args, opts)
			testutil.FailErr(t, "prepare the command", err)
			defer cleanup()
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := RunInOwnGroup(t.Context(), cmd); err != nil {
				t.Fatalf("%v: %s", err, out.String())
			}
		},
		"terminal": func(t *testing.T, args []string, opts ExecOpts) {
			session, err := StartPTY(t.Context(), python, args, PTYOpts{Launch: opts.Launch, Dir: opts.Dir, Timeout: opts.Timeout})
			testutil.FailErr(t, "start the command", err)
			defer func() { _ = session.Close() }()
			shown, _ := io.ReadAll(session)
			if err := session.Wait(); err != nil {
				t.Fatalf("%v: %s", err, shown)
			}
		},
	}
	forbidden := []string{" read hidden", " list hidden", " write held", " mode of held", " time of held", " attribute of held", " remove held"}
	for way, launch := range ways {
		for _, below := range []string{".", "deep/folder", ".agents/skills"} {
			for _, confined := range []bool{true, false} {
				t.Run(way+"/"+below+map[bool]string{true: "/sandboxed", false: "/not sandboxed"}[confined], func(t *testing.T) {
					base, err := filepath.EvalSymlinks(t.TempDir())
					testutil.FailErr(t, "resolve the test folder", err)
					project := filepath.Join(base, "project")
					for path, content := range map[string]string{
						"hidden/key": "hidden", "project/.agents/skills/a.md": "held", "project/deep/folder/file": "own", "report/probe.py": folderProbe,
					} {
						path = filepath.Join(base, path)
						testutil.FailErr(t, "create a folder", os.MkdirAll(filepath.Dir(path), 0o700))
						testutil.FailErr(t, "write a file", os.WriteFile(path, []byte(content), 0o600))
					}
					dir, report := filepath.Join(project, below), filepath.Join(base, "report", "result.json")
					plan := HostLaunch("working folder probe")
					if confined {
						c := &confine.Confinement{Roots: []string{project, filepath.Dir(report)}, ReadDenyPaths: []string{filepath.Join(base, "hidden")}, Network: confine.NetworkDeny}
						plan = AgentLaunch(LaunchAgentCommand, "working folder probe", c).WithPathAuthority(confine.NativeLaunchPaths(dir))
					}
					launch(t, []string{filepath.Join(base, "report", "probe.py"), base, report}, ExecOpts{Launch: plan, Dir: dir, Timeout: time.Minute})

					var found struct{ Done, Failed []string }
					raw, err := os.ReadFile(report)
					testutil.FailErr(t, "read the report", err)
					testutil.FailErr(t, "decode the report", json.Unmarshal(raw, &found))
					checkFolderProbe(t, confined, below == ".agents/skills", forbidden, found.Done, found.Failed)
				})
			}
		}
	}
}

func checkFolderProbe(t *testing.T, confined, held bool, forbidden, done, failed []string) {
	t.Helper()
	succeeded := map[string]bool{}
	for _, act := range done {
		succeeded[act] = true
	}
	own := []string{"one mount"}
	if !held || !confined {
		own = append(own, "link to the full path", "move to the full path", "move from the full path")
	}
	for _, act := range own {
		if !succeeded[act] {
			t.Errorf("%s did not work: %q", act, failed)
		}
	}
	for _, act := range forbidden {
		for _, spelling := range []string{"full", "relative"} {
			// Outside the sandbox the file is gone after the first removal.
			if !confined && spelling == "relative" && act != " read hidden" && act != " list hidden" {
				continue
			}
			if succeeded[spelling+act] == confined {
				t.Errorf("sandboxed %t, %s%s: worked %t; %q", confined, spelling, act, succeeded[spelling+act], failed)
			}
		}
	}
}

func TestCommandDoesNotStartInAFolderItsSandboxHides(t *testing.T) {
	admissiontest.Enable(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the test folder", err)
	project, hidden := filepath.Join(base, "project"), filepath.Join(base, "hidden")
	for _, dir := range []string{project, hidden} {
		testutil.FailErr(t, "create a folder", os.Mkdir(dir, 0o700))
	}
	testutil.FailErr(t, "write the hidden file", os.WriteFile(filepath.Join(hidden, "key"), []byte("hidden"), 0o600))
	run := func(c *confine.Confinement) (string, error) {
		plan := AgentLaunch(LaunchAgentCommand, "hidden working folder", c).WithPathAuthority(confine.NativeLaunchPaths(hidden))
		out, _, err := Run(t.Context(), "/bin/sh", []string{"-c", "echo started; stat -c %n key; cat key"}, ExecOpts{Launch: plan, Dir: hidden, Timeout: time.Minute})
		return string(out), err
	}
	c := confine.Confinement{Roots: []string{project}, Network: confine.NetworkDeny}
	if out, err := run(&c); err != nil || out != "started\nkey\nhidden" && out != "started\nkey\nhidden\n" {
		t.Fatalf("the folder is not readable before it is hidden: %v: %q", err, out)
	}
	c.ReadDenyPaths = []string{hidden}
	if out, err := run(&c); err == nil || out != "" {
		t.Fatalf("the command started in the hidden folder: %v: %q", err, out)
	}
}
