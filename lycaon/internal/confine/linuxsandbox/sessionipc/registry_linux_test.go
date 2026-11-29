package sessionipc

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryTiesEndpointsToTheirDirectoryAndSocket(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "pw-reg-") //nolint:usetesting // Unix socket addresses have a fixed size.
	testutil.FailErr(t, "create short socket directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	var reg Registry
	scope := ChatScope{ProjectID: "project", ChatID: "chat"}
	channel, err := reg.Channel(scope, root)
	testutil.FailErr(t, "open session channel", err)
	defer channel.Close()
	name := filepath.Join(root, "endpoint")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	testutil.FailErr(t, "bind endpoint", err)
	defer listener.Close()
	fd, err := unix.Open(name, unix.O_PATH|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "pin endpoint", err)
	defer unix.Close(fd)
	if errno := Reserve(int(channel.Fd()), fd); errno != 0 {
		t.Fatal(errno)
	}
	Discard(int(channel.Fd()), fd)
	if Admits(int(channel.Fd()), fd) || Register(int(channel.Fd()), fd) == 0 || ask(int(channel.Fd()), fd, 0) != unix.EINVAL {
		t.Fatal("an unregistered pathname was admitted")
	}
	linked := filepath.Join(root, "alias")
	testutil.FailErr(t, "link session root", os.Symlink(root, linked))
	if file, err := reg.Channel(scope, linked); err == nil {
		file.Close()
		t.Fatal("accepted a linked session root")
	}
	if file, err := reg.Channel(ChatScope{ProjectID: scope.ProjectID}, root); err == nil {
		file.Close()
		t.Fatal("accepted a session root without a chat identity")
	}
}

func TestRegistryRetainsTheBoundObjectUntilLaunchExit(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "pw-held-") //nolint:usetesting // Unix socket addresses have a fixed size.
	testutil.FailErr(t, "create short socket directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dir, err := unix.Open(root, unix.O_DIRECTORY|unix.O_PATH|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "pin scratch directory", err)
	defer unix.Close(dir)
	rootID, err := identify(dir, unix.S_IFDIR)
	testutil.FailErr(t, "identify scratch directory", err)
	scope := ChatScope{ProjectID: "project", ChatID: "chat"}
	session := sessionKey{chat: scope, root: rootID}
	path := filepath.Join(root, "service")
	listen := func() *net.UnixListener {
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		testutil.FailErr(t, "bind listener", err)
		ln.SetUnlinkOnClose(false)
		return ln
	}
	pin := func() int {
		fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		testutil.FailErr(t, "pin socket", err)
		return fd
	}
	original := listen()
	defer original.Close()
	var reg Registry
	owned := &launch{pins: make(map[object]int)}
	if reg.reserve(session, owned) != 0 || reg.retain(session, owned, pin()) != 0 {
		t.Fatal("socket registration failed")
	}
	reg.cancel(session, owned)
	client, err := reg.Channel(scope, root)
	testutil.FailErr(t, "open client", err)
	defer client.Close()
	before := pin()
	defer unix.Close(before)
	if !Admits(int(client.Fd()), before) {
		t.Fatal("creating session lost the endpoint")
	}
	other, err := reg.Channel(scope, t.TempDir())
	testutil.FailErr(t, "open unrelated client", err)
	defer other.Close()
	if Admits(int(other.Fd()), before) {
		t.Fatal("another scratch directory received the endpoint")
	}
	for _, foreign := range []ChatScope{
		{ProjectID: scope.ProjectID, ChatID: "other-chat"},
		{ProjectID: "other-project", ChatID: scope.ChatID},
	} {
		other, err := reg.Channel(foreign, root)
		testutil.FailErr(t, "open unrelated chat or project channel", err)
		admitted := Admits(int(other.Fd()), before)
		_ = other.Close()
		if admitted {
			t.Fatalf("unrelated scope received the endpoint: %+v", foreign)
		}
	}
	testutil.FailErr(t, "retire old socket path", os.Remove(path))
	otherListener := listen()
	defer otherListener.Close()
	after := pin()
	defer unix.Close(after)
	if Admits(int(client.Fd()), after) {
		t.Fatal("replacement endpoint was admitted")
	}
	reg.release(session, owned)
	if Admits(int(client.Fd()), before) {
		t.Fatal("closed launch retained authority")
	}
}

func TestRegistryPrunesUnlinkedSocketsAtCapacity(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "pw-limit-") //nolint:usetesting // Unix socket addresses have a fixed size.
	testutil.FailErr(t, "create short socket directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	var reg Registry
	scope, owned := sessionKey{root: object{ino: 1}}, &launch{pins: make(map[object]int)}
	defer reg.release(scope, owned)
	path := filepath.Join(root, "socket")
	for i := 0; i <= maxSessionSockets; i++ {
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		testutil.FailErr(t, "bind endpoint", err)
		fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		testutil.FailErr(t, "pin endpoint", err)
		testutil.FailErr(t, "remove endpoint", ln.Close())
		if errno := reg.reserve(scope, owned); errno != 0 {
			t.Fatal(errno)
		}
		if errno := reg.retain(scope, owned, fd); errno != 0 {
			t.Fatalf("register %d: %v", i, errno)
		}
		reg.cancel(scope, owned)
	}
	if len(owned.pins) != 1 {
		t.Fatalf("retained %d endpoints, want 1", len(owned.pins))
	}
}

func TestRegistryReservationsAreBoundedAcrossLaunches(t *testing.T) {
	var reg Registry
	session := sessionKey{root: object{ino: 1}}
	owners := make([]launch, maxSessionSockets)
	for i := range owners {
		if errno := reg.reserve(session, &owners[i]); errno != 0 {
			t.Fatalf("reserve %d: %v", i, errno)
		}
	}
	if errno := reg.reserve(session, &owners[0]); errno != unix.EBUSY {
		t.Fatalf("duplicate reservation: %v", errno)
	}
	var next launch
	if errno := reg.reserve(session, &next); errno != unix.ENOSPC {
		t.Fatalf("exhausted session: %v", errno)
	}
	reg.release(session, &owners[0])
	if errno := reg.reserve(session, &next); errno != 0 {
		t.Fatalf("reserve released capacity: %v", errno)
	}
}
