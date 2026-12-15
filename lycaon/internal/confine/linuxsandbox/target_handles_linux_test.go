//go:build linux

package linuxsandbox

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	execChildEnv     = "PW_TARGET_HANDLES_EXEC_CHILD"
	execChildPre     = "pre"
	execChildPost    = "post"
	execPostPayload  = "pw-post-exec-mem"
	execReadyTimeout = 10 * time.Second
)

var targetHandlesPostExecBuf [len(execPostPayload)]byte

// TestTargetHandlesExecChild runs two stages across unix.Exec: pre reports
// readiness, waits for a line, and replaces itself with post; post populates a
// stable buffer, reports its address, and waits until the parent terminates it.
func TestTargetHandlesExecChild(t *testing.T) {
	switch os.Getenv(execChildEnv) {
	case execChildPre:
		_, _ = os.Stdout.WriteString("ready\n")
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			os.Exit(4)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		_ = unix.Exec(exe, []string{exe, "-test.run=^TestTargetHandlesExecChild$"}, withEnv(os.Environ(), execChildEnv, execChildPost))
		os.Exit(3)
	case execChildPost:
		copy(targetHandlesPostExecBuf[:], execPostPayload)
		_, _ = fmt.Fprintf(os.Stdout, "exec %x\n", uintptr(unsafe.Pointer(&targetHandlesPostExecBuf[0])))
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		runtime.KeepAlive(&targetHandlesPostExecBuf)
		os.Exit(0)
	}
}

func readChildLine(ctx context.Context, t *testing.T, out *bufio.Reader, proc *os.Process, done <-chan struct{}, label string) string {
	t.Helper()
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		line, err := out.ReadString('\n')
		ch <- lineResult{line: line, err: err}
	}()
	select {
	case res := <-ch:
		testutil.FailErr(t, label, res.err)
		return res.line
	case <-ctx.Done():
		_ = proc.Kill()
		<-done
		<-ch
		t.Fatalf("%s: %v", label, ctx.Err())
		return ""
	}
}

func withEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func TestTargetHandlesFollowAProcessThroughExecAndExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), execReadyTimeout)
	defer cancel()

	cache := newTargetHandles()
	child := exec.Command(os.Args[0], "-test.run=^TestTargetHandlesExecChild$")
	child.Env = withEnv(os.Environ(), execChildEnv, execChildPre)
	stdin, err := child.StdinPipe()
	testutil.FailErr(t, "child input", err)
	stdout, err := child.StdoutPipe()
	testutil.FailErr(t, "child output", err)
	testutil.FailErr(t, "start child", child.Start())
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = child.Process.Kill()
		<-done
	})
	go func() { _ = child.Wait(); close(done) }()
	out := bufio.NewReader(stdout)
	line := readChildLine(ctx, t, out, child.Process, done, "child readiness")
	if line != "ready\n" {
		t.Fatalf("child readiness %q", line)
	}
	pid := child.Process.Pid
	first, err := cache.acquire(pid)
	testutil.FailErr(t, "acquire", err)
	again, err := cache.acquire(pid)
	testutil.FailErr(t, "reacquire", err)
	if again != first {
		t.Fatal("a live process's handles were not reused")
	}
	cache.release(again)

	_, err = stdin.Write([]byte("go\n"))
	testutil.FailErr(t, "release child into exec", err)
	execLine := readChildLine(ctx, t, out, child.Process, done, "post-exec readiness")
	addrHex, ok := strings.CutPrefix(strings.TrimSuffix(execLine, "\n"), "exec ")
	if !ok {
		t.Fatalf("unexpected post-exec readiness %q", execLine)
	}
	start, err := strconv.ParseUint(addrHex, 16, 64)
	testutil.FailErr(t, "parse post-exec address", err)
	var readers sync.WaitGroup
	errors := make(chan error, 32)
	want := []byte(execPostPayload)
	for range 32 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			buf := make([]byte, len(want))
			if n, err := first.readAt(pid, buf, int64(start)); err != nil {
				errors <- fmt.Errorf("read the new address space through a shared handle: %w", err)
			} else if n != len(buf) {
				errors <- fmt.Errorf("short read through a shared handle: %d bytes", n)
			} else if !bytes.Equal(buf, want) {
				errors <- fmt.Errorf("read %q from new address space, want %q", buf, want)
			}
		}()
	}
	readers.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	cache.release(first)

	_ = child.Process.Kill()
	<-done
	if _, err := cache.acquire(pid); err == nil {
		t.Fatal("acquired handles for an exited process")
	}
	if _, ok := cache.byGroup[pid]; ok {
		t.Fatal("an exited process stayed cached")
	}
}

func TestTargetHandlesBoundTheirCache(t *testing.T) {
	cache := newTargetHandles()
	own, err := cache.acquire(os.Getpid())
	testutil.FailErr(t, "acquire", err)
	cache.release(own)
	for i := 0; i < maxCachedTargets; i++ {
		cache.byGroup[-1-i] = &processHandles{pidfd: -1}
	}
	cache.mu.Lock()
	cache.sweepLocked()
	cache.mu.Unlock()
	if len(cache.byGroup) >= maxCachedTargets {
		t.Fatalf("cache kept %d entries", len(cache.byGroup))
	}
}

func TestCallerFactsReadTheCurrentRecordEachTime(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	tid := unix.Gettid()
	old := unix.Umask(0o027)
	defer unix.Umask(old)
	first, err := callerFactsOf(tid)
	testutil.FailErr(t, "first facts", err)
	unix.Umask(0o077)
	second, err := callerFactsOf(tid)
	testutil.FailErr(t, "second facts", err)
	if first.umask != 0o027 || second.umask != 0o077 || second.tgid != os.Getpid() {
		t.Fatalf("cached status read %o then %o (tgid %d), want 027 then 077", first.umask, second.umask, second.tgid)
	}
	if _, err := callerFactsOf(-1); err == nil {
		t.Fatal("read facts for no thread")
	}
}

func TestCallerFactsParseEachField(t *testing.T) {
	facts, err := parseCallerFacts([]byte("Name:\tx\nUmask:\t0022\nTgid:\t40\nNStgid:\t40\t7\nNSpid:\t41\t9\n"))
	testutil.FailErr(t, "parse", err)
	if facts != (callerFacts{tgid: 40, nsPid: 7, nsTid: 9, umask: 0o022}) {
		t.Fatalf("facts = %+v", facts)
	}
	if facts, err := parseCallerFacts([]byte("Name:\tx\n")); err == nil || facts.umask != 0o777 {
		t.Fatalf("record without a thread group: %+v %v", facts, err)
	}
}
