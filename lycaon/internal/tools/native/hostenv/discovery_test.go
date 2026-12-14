//go:build darwin || linux

package hostenv

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDiscoveryReportsNativeKeywordAndLaunchSelection(t *testing.T) {
	h := newHarness(t, defaultHost())
	tool, cat := filepath.Join(h.path, "pwtool"), filepath.Join(h.path, "cat")
	cases := []struct {
		source, stdout, stderr string
		status                 int
	}{
		{"which -- cat pwtool", "cat\n" + tool + "\n", "", 0},
		{"which git", "git\n", "", 0},
		{"which jq", "jq\n", "", 0},
		{"which missing plain if", "", "", 1},
		{"command -v cat git pwtool jq if", "cat\ngit\n" + tool + "\njq\nif\n", "", 0},
		{"command -v -- missing", "", "", 1},
		{"command -V cat pwtool if missing", "cat is a native built-in\npwtool is " + tool + "\nif is a shell keyword\n", "command: missing: not found\n", 1},
		{"type cat git", "cat is a native built-in\ngit is a native built-in\n", "", 0},
		{"type -t -- cat pwtool if", "builtin\nfile\nkeyword\n", "", 0},
		{"type -t missing", "", "", 1},
		{"type missing", "", "type: missing: not found\n", 1},
		{"type -a cat pwtool", "cat is a native built-in\ncat is " + cat + "\npwtool is " + tool + "\n", "", 0},
		{"type -a -t cat", "builtin\nfile\n", "", 0},
	}
	for _, c := range cases {
		t.Run(c.source, func(t *testing.T) {
			h.run(c.source).expectOutput(t, c.source, c.stdout, c.stderr, c.status)
		})
	}
}

// The reported program is the launch's own selection: the same final PATH
// (resolved PATH plus host resource directories) and the same refusal for a
// key a launch reserves.
func TestDiscoveryUsesTheLaunchEnvironment(t *testing.T) {
	h := newHarness(t, defaultHost())
	extra := t.TempDir()
	testutil.FailErr(t, "write extra tool", writeExecutable(filepath.Join(extra, "helper")))
	h.tc.Host.HostResourcePathExtra = []string{extra}
	selected, err := exec.LaunchLookup("helper", exec.ExecOpts{Dir: h.root, PathExtra: []string{extra}})
	testutil.FailErr(t, "launch lookup", err)
	h.run("which helper").expectOutput(t, "which helper", selected+"\n", "", 0)
	if selected != filepath.Join(extra, "helper") {
		t.Fatalf("launch selected %q", selected)
	}
	h.env = []string{"LD_PRELOAD=/tmp/x.so"}
	h.run("which pwtool").expectRefusal(t, "which with a reserved key", "COMMAND_OPERAND_INVALID")
	h.env = nil
	h.run("which pwtool").expectOutput(t, "which without reserved keys", filepath.Join(h.path, "pwtool")+"\n", "", 0)
}

func TestDiscoveryRefusesUnsupportedForms(t *testing.T) {
	h := newHarness(t, defaultHost())
	r := h.run("which --bogus cat")
	reject := r.expectRefusal(t, "which --bogus", "COMMAND_OPTION_UNSUPPORTED")
	if reject.Data["word"] != "--bogus" || reject.Data["source_start_byte"] != r.argv[1].Span.StartByte || reject.Data["source_end_byte"] != r.argv[1].Span.EndByte {
		t.Fatalf("rejection data %+v, want the --bogus word span %+v", reject.Data, r.argv[1].Span)
	}
	h.run("command cat").expectRefusal(t, "command without -v", "COMMAND_OPERAND_INVALID")
	h.cwd = "missing-directory"
	h.run("type cat").expectOutput(t, "native type needs no lookup", "cat is a native built-in\n", "", 0)
	h.run("which cat").expectOutput(t, "native which needs no lookup", "cat\n", "", 0)
	h.run("type -a cat").expectRefusal(t, "type -a cat without a launch directory", "CWD_NOT_DIRECTORY")
	h.run("which pwtool").expectRefusal(t, "which without a launch directory", "CWD_NOT_DIRECTORY")
}

type stubPythonBindings struct {
	catalogBindings
	mode             string
	bundledAvailable bool
	activeVenvPath   string
	seenName         string
	seenEnv          []string
}

func (s *stubPythonBindings) PythonBindingInfo(name string, requestEnv []string) (string, bool, string) {
	s.seenName = name
	s.seenEnv = append([]string(nil), requestEnv...)
	return s.mode, s.bundledAvailable, s.activeVenvPath
}

func TestDiscoveryReportsPythonBindingsAcrossModesAndAliases(t *testing.T) {
	t.Run("auto and bundled without fabricated paths", func(t *testing.T) {
		h := newHarness(t, defaultHost())
		pyBin := filepath.Join(h.path, "python")
		py3Bin := filepath.Join(h.path, "python3")
		testutil.FailErr(t, "write python", writeExecutable(pyBin))
		testutil.FailErr(t, "write python3", writeExecutable(py3Bin))

		auto := &stubPythonBindings{mode: "auto", bundledAvailable: true}
		h.bound = auto
		for _, c := range []struct {
			source, stdout, stderr string
			status                 int
		}{
			{"which python python3", "python\npython3\n", "", 0},
			{"command -v python python3", "python\npython3\n", "", 0},
			{"command -V python python3", "python is bundled Python (inline/scratch) or PATH\npython3 is bundled Python (inline/scratch) or PATH\n", "", 0},
			{"type python python3", "python is bundled Python (inline/scratch) or PATH\npython3 is bundled Python (inline/scratch) or PATH\n", "", 0},
			{"type -t python python3", "builtin\nbuiltin\n", "", 0},
			{"type -a python python3", "python is bundled Python (inline/scratch) or PATH\npython is " + pyBin + "\npython3 is bundled Python (inline/scratch) or PATH\npython3 is " + py3Bin + "\n", "", 0},
			{"type -a -t python", "builtin\nfile\n", "", 0},
		} {
			h.run(c.source).expectOutput(t, c.source, c.stdout, c.stderr, c.status)
		}

		forced := &stubPythonBindings{mode: "bundled", bundledAvailable: true}
		h.bound = forced
		for _, c := range []struct {
			source, stdout, stderr string
			status                 int
		}{
			{"which python3", "python3\n", "", 0},
			{"command -v python", "python\n", "", 0},
			{"command -V python3", "python3 is bundled Python\n", "", 0},
			{"type python3", "python3 is bundled Python\n", "", 0},
			{"type -t python3", "builtin\n", "", 0},
			{"type -a python3", "python3 is bundled Python\npython3 is " + py3Bin + "\n", "", 0},
		} {
			h.run(c.source).expectOutput(t, c.source, c.stdout, c.stderr, c.status)
		}

		// When PATH has no python binary, type -a still reports only bundled Python without fabricating a path.
		testutil.FailErr(t, "remove python", os.Remove(pyBin))
		h.run("type -a python").expectOutput(t, "type -a python without PATH binary", "python is bundled Python\n", "", 0)
	})

	t.Run("active venv preference and request environment propagation", func(t *testing.T) {
		h := newHarness(t, defaultHost())
		venvPy := filepath.Join(h.root, ".venv", "bin", "python3")
		stub := &stubPythonBindings{mode: "active_venv", bundledAvailable: false, activeVenvPath: venvPy}
		h.bound = stub
		h.env = []string{"VIRTUAL_ENV=" + filepath.Join(h.root, ".venv")}

		h.run("which python3").expectOutput(t, "which python3 active_venv", venvPy+"\n", "", 0)
		if stub.seenName != "python3" {
			t.Fatalf("seenName = %q, want python3", stub.seenName)
		}
		foundVenv := false
		for _, entry := range stub.seenEnv {
			if entry == "VIRTUAL_ENV="+filepath.Join(h.root, ".venv") {
				foundVenv = true
			}
		}
		if !foundVenv {
			t.Fatalf("requestEnv %v missing VIRTUAL_ENV", stub.seenEnv)
		}
		h.run("command -v python").expectOutput(t, "command -v python active_venv", venvPy+"\n", "", 0)
		h.run("command -V python3").expectOutput(t, "command -V python3 active_venv", "python3 is "+venvPy+"\n", "", 0)
		h.run("type python3").expectOutput(t, "type python3 active_venv", "python3 is "+venvPy+"\n", "", 0)
		h.run("type -t python3").expectOutput(t, "type -t python3 active_venv", "file\n", "", 0)
		h.run("type -a python3").expectOutput(t, "type -a python3 active_venv", "python3 is "+venvPy+"\n", "", 0)
	})

	t.Run("strict PATH fallback missing binary and lookup refusal", func(t *testing.T) {
		h := newHarness(t, defaultHost())
		py3Bin := filepath.Join(h.path, "python3")
		testutil.FailErr(t, "write python3", writeExecutable(py3Bin))

		for _, mode := range []string{"path", "auto"} {
			h.bound = &stubPythonBindings{mode: mode, bundledAvailable: false}
			h.run("which python3").expectOutput(t, mode+" which python3", py3Bin+"\n", "", 0)
			h.run("command -v python3").expectOutput(t, mode+" command -v python3", py3Bin+"\n", "", 0)
			h.run("command -V python3").expectOutput(t, mode+" command -V python3", "python3 is "+py3Bin+"\n", "", 0)
			h.run("type python3").expectOutput(t, mode+" type python3", "python3 is "+py3Bin+"\n", "", 0)
			h.run("type -t python3").expectOutput(t, mode+" type -t python3", "file\n", "", 0)

			h.run("which python").expectOutput(t, mode+" which missing python", "", "", 1)
			h.run("command -v python").expectOutput(t, mode+" command -v missing python", "", "", 1)
			h.run("command -V python").expectOutput(t, mode+" command -V missing python", "", "command: python: not found\n", 1)
			h.run("type python").expectOutput(t, mode+" type missing python", "", "type: python: not found\n", 1)
			h.run("type -t python").expectOutput(t, mode+" type -t missing python", "", "", 1)
		}

		h.bound = &stubPythonBindings{mode: "path", bundledAvailable: false}
		h.env = []string{"LD_PRELOAD=/tmp/blocked.so"}
		h.run("which python3").expectRefusal(t, "strict path reserved env refusal", "COMMAND_OPERAND_INVALID")
		h.env = nil
		h.cwd = "missing-directory"
		h.run("which python3").expectRefusal(t, "strict path missing cwd refusal", "CWD_NOT_DIRECTORY")
	})
}

func writeExecutable(path string) error {
	return os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755)
}
