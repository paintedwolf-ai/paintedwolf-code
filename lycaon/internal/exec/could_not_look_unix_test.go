//go:build darwin || linux

package exec

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// answer is what a source can say about the programs of a command.
type answer string

const (
	nobody       answer = "looked and found nobody"
	somebody     answer = "looked and found somebody"
	couldNotLook answer = "could not look"
)

// An end is complete exactly when no program of the command is left, whichever
// source it asked and whatever that answered. With nobody there it is always
// complete, so that nothing is kept for good.
func TestAnEndIsCompleteOnlyOnceNobodyIsLeft(t *testing.T) {
	sources := map[string]func(t *testing.T, want answer) (program int, left error){
		"the session's ID":             endBySession,
		"the identity of the leader":   endWithLeader,
		"the exit of the leader":       endByExit,
		"the identity of a process":    endByCompanion,
		"the arguments of a process":   endByArguments,
		"the sandbox mark of a launch": endByMark,
	}
	for source, end := range sources {
		for _, want := range []answer{nobody, somebody, couldNotLook} {
			t.Run(source+"/"+string(want), func(t *testing.T) {
				program, left := end(t, want)
				running := program > 0 && osprocess.Alive(program)
				if running {
					t.Cleanup(func() { _ = syscall.Kill(program, syscall.SIGKILL) })
				}
				if (left != nil) != running {
					t.Errorf("the end reported %v and a program runs: %t", left, running)
				}
				if (want == nobody) != (program == 0) {
					t.Errorf("the case has program %d", program)
				}
			})
		}
	}
}

// leftProgram starts a command in a session of its own and returns it with the
// program it leaves there, if there is one. The command itself is collected.
func leftProgram(t *testing.T, want answer) (first osprocess.Incarnation, program int) {
	t.Helper()
	script := `read go`
	if want != nobody {
		script = `sleep 30 </dev/null >/dev/null & echo $!; read go`
	}
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	input, err := cmd.StdinPipe()
	testutil.FailErr(t, "open the command's input", err)
	output, err := cmd.StdoutPipe()
	testutil.FailErr(t, "open the command's output", err)
	testutil.FailErr(t, "start the command", cmd.Start())
	first, known := osprocess.IncarnationOf(cmd.Process.Pid)
	if !known {
		t.Fatal("the command has no identity")
	}
	if want != nobody {
		line, err := bufio.NewReader(output).ReadString('\n')
		testutil.FailErr(t, "read the program's pid", err)
		program, err = strconv.Atoi(strings.TrimSpace(line))
		testutil.FailErr(t, "parse the program's pid", err)
	}
	testutil.FailErr(t, "let the command end", input.Close())
	_ = cmd.Wait() // read fails at the end of its input
	return first, program
}

func endBySession(t *testing.T, want answer) (int, error) {
	first, program := leftProgram(t, want)
	if want == couldNotLook {
		first = osprocess.Incarnation{}
	}
	return program, EndRecorded(first)
}

func endByCompanion(t *testing.T, want answer) (int, error) {
	_, program := leftProgram(t, want)
	tracked := program
	if want == nobody {
		first, _ := leftProgram(t, nobody)
		tracked = first.PID
	}
	ops := defaultReaperOps()
	if want == couldNotLook {
		ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }
	}
	if !removesDirectory(t, fmt.Sprintf("+p%d\n", tracked), ops) {
		return program, errors.New("the companion keeps the directory")
	}
	return program, nil
}

// endByArguments ends a recorded process that could be a supervisor: its program
// has left the session, where only a supervisor would find it.
func endByArguments(t *testing.T, want answer) (int, error) {
	if want != couldNotLook {
		first, program := leftProgram(t, want)
		return program, EndRecorded(first)
	}
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find the fixture's runtime", err)
	reported := filepath.Join(t.TempDir(), "program.pid")
	cmd := exec.Command(python, "-c", testutil.DetachedDaemonScript(reported, true))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start the command", cmd.Start())
	t.Cleanup(func() { _, _ = cmd.Process.Kill(), cmd.Wait() })
	program := waitForPIDFile(t, reported)
	first, known := osprocess.IncarnationOf(cmd.Process.Pid)
	if !known {
		t.Fatal("the command has no identity")
	}
	ops := defaultReaperOps()
	ops.supervises = func(osprocess.Incarnation) (bool, error) { return false, syscall.EMFILE }
	return program, ops.endRecorded(first)
}

func endWithLeader(t *testing.T, want answer) (int, error) {
	return endOfGuard(t, want, func(ops *guardOps, cmd *exec.Cmd, letGo func()) {
		identify, await := ops.incarnationOf, ops.awaitExit
		ops.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
			if want == couldNotLook && pid == cmd.Process.Pid {
				return osprocess.Incarnation{}, false
			}
			return identify(pid)
		}
		ops.awaitExit = func(pid int) bool {
			letGo()
			return await(pid)
		}
	})
}

// endByExit lets the command go on only after the guard has listed its session, if
// nobody can see it exit.
func endByExit(t *testing.T, want answer) (int, error) {
	return endOfGuard(t, want, func(ops *guardOps, _ *exec.Cmd, letGo func()) {
		await, members, first := ops.awaitExit, ops.sessionMembers, sync.OnceFunc(letGo)
		ops.awaitExit = func(pid int) bool {
			if want == couldNotLook {
				return false
			}
			first()
			return await(pid)
		}
		ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
			defer first()
			return members(sid)
		}
	})
}

// endOfGuard runs a command that ends by itself once it is let go, and may leave a
// program, under a guard with the given faults. It settles the command as a
// pipeline or a terminal does: nothing else stops it before the release.
func endOfGuard(t *testing.T, want answer, faults func(ops *guardOps, cmd *exec.Cmd, letGo func())) (int, error) {
	t.Helper()
	program := 0
	dir := t.TempDir()
	script := `read go`
	if want != nobody {
		script += `; sleep 30 </dev/null & echo $! > next && mv next program.pid`
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Dir = dir
	input, err := cmd.StdinPipe()
	testutil.FailErr(t, "open the command's input", err)
	group, err := guardProcessGroup(cmd, func() {})
	testutil.FailErr(t, "guard the command", err)
	faults(&group.guard.(*unixGuard).ops, cmd, func() {
		_, err := io.WriteString(input, "\n")
		testutil.FailErr(t, "let the command go on", err)
		if want != nobody {
			program = waitForPIDFile(t, filepath.Join(dir, "program.pid"))
		}
	})
	testutil.FailErr(t, "start the command", group.start())
	testutil.FailErr(t, "wait for the command", group.guard.wait(cmd))
	return program, group.guard.release()
}
