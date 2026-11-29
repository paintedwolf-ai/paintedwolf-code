//go:build linux

package confine_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

const ipcProbeEnv = "PW_CONFINE_IPC_PROBE"
const ipcIDsEnv = "PW_CONFINE_IPC_IDS"
const ipcTestFlag = "-test.run=^TestLinuxIPCProbeProcess$"
const ipcMarker = 73

// Linux semctl commands from include/uapi/linux/sem.h, absent from x/sys/unix.
const semGetValue = 12
const semSetValue = 16

type ipcObjects struct {
	SharedMemory int
	Semaphore    int
	MessageQueue int
}

type ipcMessage struct {
	Type  int64
	Value int64
}

func ipcCall(call, id, arg, flags uintptr, data uintptr) (uintptr, error) {
	r, _, errno := unix.Syscall6(call, id, arg, flags, data, 0, 0)
	if errno != 0 {
		return r, errno
	}
	return r, nil
}

func newIPCObjects() (*ipcObjects, error) {
	o := &ipcObjects{SharedMemory: -1, Semaphore: -1, MessageQueue: -1}
	var err error
	o.SharedMemory, err = unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err == nil {
		var id uintptr
		id, err = ipcCall(unix.SYS_SEMGET, unix.IPC_PRIVATE, 1, unix.IPC_CREAT|0o600, 0)
		o.Semaphore = int(id)
	}
	if err == nil {
		var id uintptr
		id, err = ipcCall(unix.SYS_MSGGET, unix.IPC_PRIVATE, unix.IPC_CREAT|0o600, 0, 0)
		o.MessageQueue = int(id)
	}
	if err == nil {
		var memory []byte
		memory, err = unix.SysvShmAttach(o.SharedMemory, 0, 0)
		if err == nil {
			memory[0] = ipcMarker
			err = unix.SysvShmDetach(memory)
		}
	}
	if err == nil {
		_, err = ipcCall(unix.SYS_SEMCTL, uintptr(o.Semaphore), 0, semSetValue, ipcMarker)
	}
	if err == nil {
		err = o.sendMessage()
	}
	if err != nil {
		_ = o.remove()
		return nil, err
	}
	return o, nil
}

func (o *ipcObjects) sendMessage() error {
	m := ipcMessage{Type: 1, Value: ipcMarker}
	_, _, errno := unix.Syscall6(unix.SYS_MSGSND, uintptr(o.MessageQueue), uintptr(unsafe.Pointer(&m)), 8, unix.IPC_NOWAIT, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func (o *ipcObjects) remove() error {
	var result error
	if o.SharedMemory >= 0 {
		_, err := unix.SysvShmCtl(o.SharedMemory, unix.IPC_RMID, nil)
		result = errors.Join(result, err)
	}
	if o.Semaphore >= 0 {
		_, err := ipcCall(unix.SYS_SEMCTL, uintptr(o.Semaphore), 0, unix.IPC_RMID, 0)
		result = errors.Join(result, err)
	}
	if o.MessageQueue >= 0 {
		_, err := ipcCall(unix.SYS_MSGCTL, uintptr(o.MessageQueue), unix.IPC_RMID, 0, 0)
		result = errors.Join(result, err)
	}
	return result
}

func (o *ipcObjects) check(private bool) error {
	memory, shmErr := unix.SysvShmAttach(o.SharedMemory, 0, unix.SHM_RDONLY)
	if shmErr == nil {
		defer func() { _ = unix.SysvShmDetach(memory) }()
		if private && memory[0] != ipcMarker {
			return fmt.Errorf("shared memory marker = %d", memory[0])
		}
	}
	value, semErr := ipcCall(unix.SYS_SEMCTL, uintptr(o.Semaphore), 0, semGetValue, 0)
	if private && semErr == nil && value != ipcMarker {
		return fmt.Errorf("semaphore value = %d", value)
	}
	m := ipcMessage{}
	_, _, msgErr := unix.Syscall6(unix.SYS_MSGRCV, uintptr(o.MessageQueue), uintptr(unsafe.Pointer(&m)), 8, 0, unix.IPC_NOWAIT, 0)
	if private {
		if msgErr != 0 {
			return fmt.Errorf("receive message: %w", msgErr)
		}
		if m.Value != ipcMarker {
			return fmt.Errorf("message value = %d", m.Value)
		}
		return errors.Join(shmErr, semErr, o.sendMessage())
	}
	if shmErr == nil || semErr == nil || msgErr == 0 {
		return fmt.Errorf("foreign IPC reachable: shared memory denied=%t semaphore denied=%t message queue denied=%t",
			shmErr != nil, semErr != nil, msgErr != 0)
	}
	return nil
}

func ipcEnv(mode string, objects *ipcObjects) []string {
	raw, _ := json.Marshal(objects)
	return append(os.Environ(), ipcProbeEnv+"="+mode, ipcIDsEnv+"="+string(raw))
}

func TestLinuxIPCProbeProcess(t *testing.T) {
	mode := os.Getenv(ipcProbeEnv)
	if mode == "" {
		return
	}
	if err := runIPCProbe(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runIPCProbe(mode string) error {
	if mode != "owner" {
		var o ipcObjects
		if err := json.Unmarshal([]byte(os.Getenv(ipcIDsEnv)), &o); err != nil {
			return err
		}
		return o.check(mode == "check")
	}
	o, err := newIPCObjects()
	if err != nil {
		return err
	}
	defer func() { _ = o.remove() }()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.Command(self, ipcTestFlag)
	child.Env = ipcEnv("check", o)
	if output, err := child.CombinedOutput(); err != nil {
		return fmt.Errorf("same-action descendant: %w: %s", err, output)
	}
	if err := json.NewEncoder(os.Stdout).Encode(o); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

func TestLinuxIPCIsolatesHostAndSiblingActions(t *testing.T) {
	self := requireLinuxSandbox(t)
	host, err := newIPCObjects()
	testutil.FailErr(t, "create host IPC fixtures", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove host IPC fixtures", host.remove()) })
	native := exec.Command(self, ipcTestFlag)
	native.Env = ipcEnv("check", host)
	output, err := native.CombinedOutput()
	if err != nil {
		t.Fatalf("native IPC fixture failed: %v: %s", err, output)
	}
	c := denyConfinement(t.TempDir())
	status, out := linuxConfinedRun(t, self, c, ipcEnv("deny", host), self, ipcTestFlag)
	if !status.Exited() || status.ExitStatus() != 0 {
		t.Fatalf("host IPC isolation: %v: %s", status, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, cleanup, err := confinetest.Command(ctx, helperBinary(t, self), self, []string{ipcTestFlag}, c)
	testutil.FailErr(t, "build sibling owner command", err)
	defer cleanup()
	owner.Env = ipcEnv("owner", nil)
	input, err := owner.StdinPipe()
	testutil.FailErr(t, "owner stdin", err)
	defer func() { _ = input.Close() }()
	stdout, err := owner.StdoutPipe()
	testutil.FailErr(t, "owner stdout", err)
	owner.Stderr = os.Stderr
	testutil.FailErr(t, "start sibling owner", owner.Start())
	defer func() { cancel(); _ = owner.Wait() }()
	var sibling ipcObjects
	testutil.FailErr(t, "read sibling IPC identifiers", json.NewDecoder(stdout).Decode(&sibling))
	status, out = linuxConfinedRun(t, self, c, ipcEnv("deny", &sibling), self, ipcTestFlag)
	if !status.Exited() || status.ExitStatus() != 0 {
		t.Fatalf("sibling IPC isolation: %v: %s", status, out)
	}
	testutil.FailErr(t, "finish sibling owner", input.Close())
	testutil.FailErr(t, "wait for sibling owner", owner.Wait())
	testutil.FailErr(t, "host IPC remains intact", host.check(true))
}

func TestLinuxSessionSocketAcrossCommands(t *testing.T) {
	testLinuxSessionSocketAcrossCommands(t, false)
}

func TestLinuxReviewedFolderSocketAcrossCommands(t *testing.T) {
	testLinuxSessionSocketAcrossCommands(t, true)
}

func testLinuxSessionSocketAcrossCommands(t *testing.T, reviewed bool) {
	t.Helper()
	self := requireLinuxSandbox(t)
	state, err := os.MkdirTemp("/tmp", "pw-uds-") //nolint:usetesting // Unix socket addresses have a fixed size.
	testutil.FailErr(t, "create session fixture", err)
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("LYCAON_CONFIG_DIR", state)
	folders := scratch.New(state)
	project := t.TempDir()
	session := func(id string) confine.Confinement {
		dirs, err := folders.Ensure(id)
		testutil.FailErr(t, "prepare session", err)
		c := denyConfinement(project)
		c.ProjectID = "ipc-project"
		c.Workspaces.SessionScratch = dirs.Scratch
		return c
	}
	bind := func(c *confine.Confinement, chat string) *confine.ActionLease {
		t.Helper()
		lease, err := confine.BindAction(c, confine.EgressCommand{ProjectID: c.ProjectID, SessionID: chat, RootSessionID: chat})
		testutil.FailErr(t, "bind fixture socket scope", err)
		return lease
	}
	owner, worker := session("owner"), session("worker")
	directory := owner.Workspaces.SessionScratch
	unreviewed := owner
	if reviewed {
		directory = shortTempDir(t)
		owner.GrantedWriteRoots = []string{directory}
		worker.GrantedWriteRoots = []string{directory}
	}
	listenerPath := filepath.Join(directory, "service.sock")
	hostPath := filepath.Join(directory, "external.sock")
	greeter(t, "unix", hostPath)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	listen := `import socket, sys
with socket.socket(socket.AF_UNIX) as server:
    server.bind(sys.argv[1])
    server.listen()
    print("listening", flush=True)
    with server.accept()[0] as peer: peer.sendall(b"session")
`
	boundOwner := owner
	listener := bind(&boundOwner, "owner")
	defer listener.Close(t.Context())
	server, release, err := confinetest.Command(ctx, helperBinary(t, self), "/usr/bin/python3", []string{"-I", "-c", listen, listenerPath}, boundOwner)
	testutil.FailErr(t, "prepare listener", err)
	defer release()
	stdout, err := server.StdoutPipe()
	testutil.FailErr(t, "open listener output", err)
	var diagnostic bytes.Buffer
	server.Stderr = &diagnostic
	testutil.FailErr(t, "start listener", server.Start())
	defer func() { cancel(); _ = server.Wait() }()
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || ready != "listening\n" {
		_ = server.Wait()
		t.Fatalf("session listener startup %q: %v: %s", ready, err, diagnostic.String())
	}
	dial := `import socket, sys
with socket.socket(socket.AF_UNIX) as client:
    try:
        client.connect(sys.argv[1])
        print(client.recv(7).decode())
    except OSError as e: print("errno", e.errno)
`
	probe := func(c confine.Confinement, chat, path, want string) {
		t.Helper()
		lease := bind(&c, chat)
		defer lease.Close(t.Context())
		status, out := linuxConfinedRun(t, self, c, nil, "/usr/bin/python3", "-I", "-c", dial, path)
		if !status.Exited() || status.ExitStatus() != 0 || !strings.Contains(out, want+"\n") {
			t.Fatalf("session %s accessing %s: status %v; output %q; want %q", c.Workspaces.SessionScratch, path, status, out, want)
		}
	}
	probe(owner, "owner", hostPath, "errno 13")
	probe(owner, "unrelated", listenerPath, "errno 13")
	if reviewed {
		probe(unreviewed, "owner", listenerPath, "errno 13")
		probe(worker, "worker", listenerPath, "errno 13")
	}
	alias := filepath.Join(worker.Workspaces.SessionScratch, "other-session.sock")
	testutil.FailErr(t, "link socket into other session", os.Link(listenerPath, alias))
	probe(worker, "worker", alias, "errno 13")
	moved := filepath.Join(directory, "moved.sock")
	testutil.FailErr(t, "rename session socket", os.Rename(listenerPath, moved))
	testutil.FailErr(t, "reuse original selector", os.Rename(hostPath, listenerPath))
	probe(owner, "owner", listenerPath, "errno 13")
	probe(owner, "owner", moved, "session")
	if reviewed {
		return
	}

	shared, err := os.MkdirTemp("/var/tmp", "pw-shared-") //nolint:usetesting // Exercise the machine-wide directory.
	testutil.FailErr(t, "create shared directory fixture", err)
	t.Cleanup(func() { _ = os.RemoveAll(shared) })
	granted := owner
	granted.GrantedWriteRoots = []string{"/var/tmp"}
	grantedLease := bind(&granted, "owner")
	defer grantedLease.Close(t.Context())
	sharedProbe := `import pathlib, socket, sys
root = pathlib.Path(sys.argv[1])
(root / "file").write_text("approved")
with socket.socket(socket.AF_UNIX) as server:
    try: server.bind(str(root / "socket"))
    except OSError as e: print("bind errno", e.errno)
`
	status, out := linuxConfinedRun(t, self, granted, nil, "/usr/bin/python3", "-I", "-c", sharedProbe, shared)
	if status.ExitStatus() != 0 || !strings.Contains(out, "bind errno 13") {
		t.Fatalf("shared directory grant: status %v, output %q", status, out)
	}
	contents, err := os.ReadFile(filepath.Join(shared, "file"))
	testutil.FailErr(t, "read granted shared file", err)
	if string(contents) != "approved" {
		t.Fatalf("shared file contains %q", contents)
	}
}
