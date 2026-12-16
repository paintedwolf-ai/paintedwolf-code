package hostsyntax_test

import (
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// The host interpreter shares Portable Python's grammar and surrogateescape
// filesystem decoding; toolhost repeats this check inside Portable Python.
func TestPythonFolderPathsEvaluateToTheirFile(t *testing.T) {
	python := requireProgram(t, "python3")
	names := append(hostileNames(), "d\x00x")
	var code strings.Builder
	code.WriteString("import os\nran, bad = 0, []\n")
	for i, name := range names {
		fmt.Fprintf(&code, "ran += 1\nif %s != os.path.join(os.environ['output'], bytes.fromhex('%s').decode('utf-8', 'surrogateescape')): bad.append(%d)\n",
			hostsyntax.PythonFolderPath("output", name), hex.EncodeToString([]byte(name)), i)
	}
	code.WriteString("ran += 1\nif " + hostsyntax.PythonFolderPath("output", "").String() + " != os.environ['output']: bad.append(-1)\nprint(ran, bad)\n")
	cmd := exec.Command(python, "-I", "-c", code.String())
	cmd.Env = []string{"output=/session/out", "PYTHONIOENCODING=utf-8"}
	stdout, err := cmd.CombinedOutput()
	if want := fmt.Sprintf("%d []\n", len(names)+1); err != nil || string(stdout) != want {
		t.Fatalf("interpreter result %q (%v), want %q", stdout, err, want)
	}
}

// recordingProgram writes a script under a folder named name that appends its
// own path to a log, returning the script path and the log.
func recordingProgram(t *testing.T, base, name, then string) (string, string) {
	t.Helper()
	dir := filepath.Join(base, "p"+name)
	program := filepath.Join(dir, "prog")
	log := filepath.Join(base, "log")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create program folder %q: %v", dir, err)
	}
	script := "#!/bin/sh\nprintf '%s\\0' \"$0\" >> " + hostsyntax.ShellWord(log).String() + "\n" + then + "\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatalf("write program %q: %v", program, err)
	}
	_ = os.Remove(log)
	return program, log
}

// ranOnly reports whether the log records at least one run, all of program.
func ranOnly(log, program string) (bool, string) {
	raw, err := os.ReadFile(log)
	if err != nil {
		return false, ""
	}
	runs := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	for _, run := range runs {
		if run != program {
			return false, run
		}
	}
	return true, ""
}

// ssh expands %-tokens in ProxyCommand before its shell runs it; the encoded
// value must make ssh run exactly the named program.
func TestSSHProxyCommandRunsTheNamedProgram(t *testing.T) {
	ssh := requireProgram(t, "ssh")
	base := t.TempDir()
	for _, name := range hostileNames() {
		if !utf8.ValidString(name) {
			continue // some file systems refuse names that are not UTF-8
		}
		program, log := recordingProgram(t, base, name, "exit 1")
		value := hostsyntax.SSHProxyCommand([]string{program}, "%h", "%p")
		cmd := exec.Command(ssh, "-F", "/dev/null", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
			"-o", "ProxyCommand="+value, "target.invalid", "true")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + base}
		_ = cmd.Run() // the proxy closes the connection; only which program ran matters
		if ok, got := ranOnly(log, program); !ok {
			t.Fatalf("ssh ran %q for program %q", got, program)
		}
	}
}

// git expands %f in a filter command; the encoded program must run as named
// while the appended placeholder still receives the path.
func TestGitFilterProgramRunsTheNamedProgram(t *testing.T) {
	git := bundledGit(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + base, "GIT_CONFIG_NOSYSTEM=1"}
	run := func(args ...string) error {
		cmd := exec.Command(git, args...)
		cmd.Dir, cmd.Env = repo, env
		return cmd.Run()
	}
	if err := os.MkdirAll(repo, 0o700); err != nil || run("init", "-q") != nil {
		t.Fatalf("create repository: %v", err)
	}
	for _, file := range [][2]string{{".gitattributes", "*.bin filter=probe\n"}, {"a.bin", "data\n"}} {
		if err := os.WriteFile(filepath.Join(repo, file[0]), []byte(file[1]), 0o600); err != nil {
			t.Fatalf("write %s: %v", file[0], err)
		}
	}
	for _, name := range hostileNames() {
		if !utf8.ValidString(name) {
			continue // some file systems refuse names that are not UTF-8
		}
		program, log := recordingProgram(t, base, name, "cat")
		filter := hostsyntax.GitFilterCommand([]string{program, "clean", "--"}, "%f")
		_ = run("rm", "-q", "--cached", "--ignore-unmatch", "a.bin")
		if err := run("-c", "filter.probe.clean="+filter, "-c", "filter.probe.required=true", "add", "a.bin"); err != nil {
			t.Fatalf("git refused filter for %q: %v", name, err)
		}
		if ok, got := ranOnly(log, program); !ok {
			t.Fatalf("git ran %q for program %q", got, program)
		}
	}
}

// ssh splits a list-valued option such as UserKnownHostsFile into words with
// its own quoting and expands %-tokens in each; the encoded list must reach
// ssh's configuration as exactly the given paths.
func TestSSHConfigPathsReachSSHAsTheGivenFiles(t *testing.T) {
	ssh := requireProgram(t, "ssh")
	for _, name := range hostileNames() {
		if strings.Contains(name, "\n") || !utf8.ValidString(name) {
			continue // ssh -G prints one option per line in the locale's text
		}
		paths := []string{"/known/p" + name, "/mirror/" + name + "/hosts"}
		value, ok := hostsyntax.SSHConfigPaths(paths...)
		got, accepted := sshKnownHostsFiles(ssh, paths[0], paths[1])
		if !ok {
			// A refused name is one ssh would expand: it fails or reads other files.
			if accepted && got == strings.Join(paths, " ") {
				t.Errorf("refused %q, which ssh reads back unchanged", name)
			}
			continue
		}
		got, accepted = sshKnownHostsFilesValue(ssh, value)
		if !accepted || got != strings.Join(paths, " ") {
			t.Errorf("ssh read the paths for %q as %q (accepted %t)", name, got, accepted)
		}
	}
}

// sshKnownHostsFiles hands ssh the paths double-quoted with only ssh's own
// quoting escaped, the closest form a refused name could take.
func sshKnownHostsFiles(ssh string, paths ...string) (string, bool) {
	quoted := make([]string, len(paths))
	for i, path := range paths {
		quoted[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(path) + `"`
	}
	return sshKnownHostsFilesValue(ssh, strings.Join(quoted, " "))
}

func sshKnownHostsFilesValue(ssh, value string) (string, bool) {
	cmd := exec.Command(ssh, "-G", "-F", "/dev/null", "-o", "UserKnownHostsFile="+value, "target.invalid")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if files, ok := strings.CutPrefix(line, "userknownhostsfile "); ok {
			return files, true
		}
	}
	return "", false
}
