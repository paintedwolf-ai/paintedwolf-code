//go:build linux

package linuxsandbox

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox/metadatacall"
	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// seccompNotif mirrors struct seccomp_notif.
type seccompNotif struct {
	ID    uint64
	PID   uint32
	Flags uint32
	Nr    int32
	Arch  uint32
	IP    uint64
	Args  [6]uint64
}

// seccompNotifResp mirrors struct seccomp_notif_resp.
type seccompNotifResp struct {
	ID    uint64
	Val   int64
	Error int32
	Flags uint32
}

// seccompNotifAddfd mirrors struct seccomp_notif_addfd.
type seccompNotifAddfd struct {
	ID         uint64
	Flags      uint32
	SrcFD      uint32
	NewFD      uint32
	NewFDFlags uint32
}

// maxSockaddr bounds the address the supervisor copies from the target.
const maxSockaddr = 128

// serveNotifications answers the sandbox's notified calls until the listener
// closes, which happens when the last sandboxed process exits.
func (s *supervisor) serveNotifications(listener int) {
	defer func() { _ = unix.Close(listener) }()
	for {
		var n seccompNotif
		if err := ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_RECV, unsafe.Pointer(&n)); err != nil {
			// ENOENT is a call whose caller was interrupted, for instance by
			// the Go runtime's preemption signal, before it could be read;
			// the caller retries it. Closing the listener would instead fail
			// every later notified call with ENOSYS.
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ENOENT) {
				continue
			}
			return
		}
		// The performer serves one name-creating call at a time, so answering
		// those here costs no concurrency and saves waking another thread;
		// socket calls, which can wait on the network, run beside the loop.
		if isPathCall(n.Nr) || metadatacall.Observes(uint32(n.Nr)) {
			s.answer(listener, n)
			continue
		}
		go s.answer(listener, n)
	}
}

// answer performs one notified call and replies with its result. Any failure
// to read the call refuses it: a call is never run unexamined.
func (s *supervisor) answer(listener int, n seccompNotif) {
	result, errno, examined := s.perform(listener, n)
	if !examined {
		s.refusals.report(Refusal{Unexamined: true})
	}
	if errno == errAnswered {
		return
	}
	resp := seccompNotifResp{ID: n.ID, Val: result}
	if errno == errMetadataContinue {
		resp.Flags = unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE
	} else if errno != 0 {
		resp = seccompNotifResp{ID: n.ID, Error: -int32(errno)}
	}
	_ = ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&resp))
}

// namespaceInit reports whether the caller is the sandbox's PID 1, which is
// always the helper.
func namespaceInit(n seccompNotif) bool {
	caller, err := callerFactsOf(int(n.PID))
	return err == nil && caller.nsPid == 1
}

// perform returns the call's result or the errno to answer with, and whether
// the supervisor could examine the call at all. A call that ended before it
// was examined is not reported.
func (s *supervisor) perform(listener int, n seccompNotif) (int64, unix.Errno, bool) {
	start := slices.Contains(execSyscalls, uint32(n.Nr))
	first := start && s.started.CompareAndSwap(false, true)
	target, err := s.openTarget(listener, n)
	if errors.Is(err, unix.EACCES) && (first || isPathCall(n.Nr) && namespaceInit(n)) {
		// PID 1 closes its memory before it starts the target, which shares that
		// memory until then. It asked for the target's file beforehand.
		return 0, errMetadataContinue, true
	}
	if err != nil {
		return 0, unix.EACCES, errors.Is(err, unix.ESRCH)
	}
	defer target.close()
	if operand, ok := metadatacall.Decode(uint32(n.Nr), n.Args, target.read); ok {
		return s.observeMetadata(target, operand)
	}
	if start {
		return s.observeExec(target, n)
	}
	if restartsAnsweredCalls() && !holdCaller(target, n) {
		return 0, unix.EINTR, true
	}
	if isPathCall(n.Nr) {
		return s.performPath(target, n)
	}
	if isDirListCall(n.Nr) {
		return s.performDirList(target, n)
	}
	fd := int(int32(n.Args[0]))
	sock, err := unix.PidfdGetfd(target.pidfd, fd, 0)
	if err != nil {
		// A descriptor that is not open is the caller's own error.
		return 0, errnoOf(err, unix.EBADF), errors.Is(err, unix.EBADF)
	}
	defer func() { _ = unix.Close(sock) }()
	info, err := describeSocket(sock)
	if err != nil {
		return 0, errnoOf(err, unix.ENOTSOCK), true
	}
	result, errno := s.decideAndPerform(target, n, fd, sock, info)
	return result, errno, true
}

func (s *supervisor) decideAndPerform(target *targetProcess, n seccompNotif, fd, sock int, info socketInfo) (int64, unix.Errno) {
	req := SocketRequest{Stream: info.typ == unix.SOCK_STREAM, Seqpacket: info.typ == unix.SOCK_SEQPACKET}
	cookie, _ := unix.GetsockoptUint64(sock, unix.SOL_SOCKET, unix.SO_COOKIE)
	req.HostSocket, req.HostListener = s.host.lookup(cookie)

	var raw []byte
	switch n.Nr {
	case unix.SYS_LISTEN:
		req.Op = OpListen
	case unix.SYS_CONNECT, unix.SYS_BIND:
		req.Op = OpConnect
		if n.Nr == unix.SYS_BIND {
			req.Op = OpBind
		}
		size := int(n.Args[2])
		if size < 0 || size > maxSockaddr {
			return 0, unix.EINVAL
		}
		raw = make([]byte, size)
		if err := target.read(n.Args[1], raw); err != nil {
			return 0, unix.EFAULT
		}
	default:
		return 0, unix.ENOSYS
	}
	if req.Op != OpListen {
		err := s.decodeAddress(&req, info, raw, target)
		if errors.Is(err, errUnresolvedSocketPath) {
			// What a relative path names depends on a working directory the
			// supervisor could not read, so it cannot decide the call.
			if target.valid() {
				s.refusals.report(Refusal{Unexamined: true, Process: target.comm()})
			}
			return 0, unix.EACCES
		}
		if errors.Is(err, errUnisolatedFamily) {
			s.refusals.report(Refusal{Operation: refusalOperation(req.Op), Target: "family:" + strconv.Itoa(info.domain), Process: target.comm()})
			return 0, unix.EAFNOSUPPORT
		}
		if err != nil {
			return 0, unix.EINVAL
		}
	}
	if !target.valid() {
		return 0, unix.EINTR
	}
	if req.Op == OpConnect {
		letSignalsInterrupt(target.listener, n)
	}
	decision := s.network.Decide(req)
	if decision.Refusal != nil {
		decision.Refusal.Process = target.comm()
		s.refusals.report(*decision.Refusal)
	}
	switch decision.Action {
	case Refuse:
		return 0, unix.EACCES
	case SessionSocket:
		return s.performSessionSocket(target, req, sock)
	case HostSocket:
		return s.hostSocketCall(target, fd, sock, info, req, decision)
	case Perform:
		// Performed below on the supervisor's descriptor.
	}
	if decision.Relay {
		s.relays.ensureToHost(req.IP)
	}
	switch req.Op {
	case OpListen:
		result, errno := rawResult(unix.Syscall(unix.SYS_LISTEN, uintptr(sock), uintptr(n.Args[1]), 0))
		if port := boundPort(sock); errno == 0 && req.HostListener && port != 0 {
			s.refusals.listens(port)
		}
		return result, errno
	case OpBind:
		bind := func() (int64, unix.Errno) {
			return rawResult(unix.Syscall(unix.SYS_BIND, uintptr(sock), uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw))))
		}
		if decision.Expose.IsValid() {
			return s.relays.expose(decision.Expose, req.IP, bind)
		}
		return bind()
	default:
		if req.Unix != "" {
			// Only the retained destination reaches connect. The selector may
			// have been replaced after the decision without redirecting this call.
			if decision.SocketFD < SocketReferenceFD {
				return 0, unix.EACCES
			}
			return 0, s.connectUnix(sock, decision.SocketFD)
		}
		if len(raw) == 0 {
			return 0, unix.EINVAL
		}
		return rawResult(unix.Syscall(unix.SYS_CONNECT, uintptr(sock), uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw))))
	}
}

// errUnisolatedFamily marks an address of a family the sandbox's namespaces
// do not isolate.
var errUnisolatedFamily = errors.New("socket family is not isolated by the sandbox")

// refusalOperation names a refused call in the macOS kernel's vocabulary.
func refusalOperation(op SocketOp) string {
	if op == OpBind {
		return "network-bind"
	}
	return "network-outbound"
}

// boundPort is the TCP port sock is bound to, or zero.
func boundPort(sock int) uint16 {
	address, err := unix.Getsockname(sock)
	if err != nil {
		return 0
	}
	switch address := address.(type) {
	case *unix.SockaddrInet4:
		return uint16(address.Port) // #nosec G115 -- the kernel reports a 16-bit port
	case *unix.SockaddrInet6:
		return uint16(address.Port) // #nosec G115 -- the kernel reports a 16-bit port
	default:
		return 0
	}
}

// decodeAddress fills the request's address from the supervisor's copy.
func (s *supervisor) decodeAddress(req *SocketRequest, info socketInfo, raw []byte, target *targetProcess) error {
	if len(raw) < 2 {
		return errors.New("short address")
	}
	family := binary.NativeEndian.Uint16(raw[:2])
	switch {
	case family == unix.AF_UNSPEC:
		return nil
	case family == unix.AF_UNIX:
		path := raw[2:]
		if len(path) == 0 || path[0] == 0 {
			req.Abstract = true
			return nil
		}
		if i := indexByte(path, 0); i >= 0 {
			path = path[:i]
		}
		rawPath := string(path)
		dir, base := rawPath, ""
		if req.Op == OpBind {
			dir, base = filepath.Split(rawPath)
			if base == "" || base == "." || base == ".." {
				return errUnresolvedSocketPath
			}
			if dir == "" {
				dir = "."
			}
		}
		resolved, ok := resolveSocketPath(dir, target)
		if !ok {
			return errUnresolvedSocketPath
		}
		if base != "" {
			resolved = filepath.Join(resolved, base)
		}
		req.Unix = resolved
		return nil
	case family == unix.AF_INET && len(raw) >= 8:
		port := binary.BigEndian.Uint16(raw[2:4])
		req.IP = netip.AddrPortFrom(netip.AddrFrom4([4]byte(raw[4:8])), port)
	case family == unix.AF_INET6 && len(raw) >= 24:
		port := binary.BigEndian.Uint16(raw[2:4])
		req.IP = netip.AddrPortFrom(netip.AddrFrom16([16]byte(raw[8:24])), port)
	case info.domain == unix.AF_UNIX || slices.Contains(isolatedSocketFamilies, uint32(info.domain)):
		// The kernel answers an address of another family on these sockets
		// inside the sandbox's own namespaces.
		return nil
	default:
		// The filter creates no socket of another family; one that reached
		// the sandbox anyway is not one the namespaces isolate.
		return errUnisolatedFamily
	}
	if req.Op == OpConnect && req.IP.Addr().Unmap().IsLoopback() && !req.HostSocket {
		req.SandboxListener = sandboxListens(target.pid, info.typ, req.IP.Port())
	}
	return nil
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// errUnresolvedSocketPath marks a pathname the supervisor could not resolve.
var errUnresolvedSocketPath = errors.New("socket destination cannot be resolved")

// resolveSocketPath gives a path-socket address the meaning the target's
// working directory gives it, with symbolic links resolved, so a grant matches
// the socket it names whatever spelling reaches it. A relative path whose
// working directory cannot be read has no meaning the supervisor can decide.
func resolveSocketPath(path string, target *targetProcess) (string, bool) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Readlink("/proc/" + strconv.Itoa(target.pid) + "/cwd")
		if err != nil || !filepath.IsAbs(cwd) {
			return "", false
		}
		path = cwd + "/" + path
	}
	// Resolve traversal in the existing prefix before appending missing names.
	if slices.Contains(strings.Split(path, "/"), "..") {
		prefix, suffix := path, ""
		for {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err == nil {
				return fspath.CanonicalPathOrMissing(resolved + suffix)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", false
			}
			dir, leaf := filepath.Split(strings.TrimRight(prefix, "/"))
			if leaf == "" || leaf == "." || leaf == ".." {
				return "", false
			}
			suffix, prefix = "/"+leaf+suffix, dir
		}
	}
	return fspath.CanonicalPathOrMissing(path)
}

// hostSocketCall runs an admitted call on a fresh socket in the host's
// namespace and, once it succeeds, puts that socket in the target's place.
func (s *supervisor) hostSocketCall(target *targetProcess, fd, sock int, info socketInfo, req SocketRequest, d Decision) (int64, unix.Errno) {
	host, err := unix.Socket(info.domain, info.typ|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, info.protocol)
	if err != nil {
		return 0, errnoOf(err, unix.EACCES)
	}
	defer func() { _ = unix.Close(host) }()
	copySocketOptions(sock, host)
	listener, inProgress := false, false
	switch req.Op {
	case OpBind:
		family, sa := sockaddrOf(d.Bind)
		if family != info.domain {
			_, sa = sockaddrOf(netip.AddrPortFrom(netip.AddrFrom16(d.Bind.Addr().As16()), d.Bind.Port()))
		}
		if err := unix.Bind(host, sa); err != nil {
			return 0, errnoOf(err, unix.EACCES)
		}
		// Listening at once leaves no bound, unconnected host socket that a
		// later call could point somewhere else.
		if err := unix.Listen(host, unix.SOMAXCONN); err != nil {
			return 0, errnoOf(err, unix.EACCES)
		}
		listener = true
	default:
		_, sa := sockaddrOf(req.IP)
		if info.domain == unix.AF_INET6 && req.IP.Addr().Is4() {
			_, sa = sockaddrOf(netip.AddrPortFrom(netip.AddrFrom16(req.IP.Addr().As16()), req.IP.Port()))
		}
		if errno := connectHost(host, sa, target, info.nonblocking); errno == unix.EINPROGRESS {
			inProgress = true
		} else if errno != 0 {
			return 0, errno
		}
	}
	if !info.nonblocking {
		_ = unix.SetNonblock(host, false)
	}
	cookie, err := unix.GetsockoptUint64(host, unix.SOL_SOCKET, unix.SO_COOKIE)
	if err != nil {
		return 0, unix.EACCES
	}
	s.host.mark(cookie, listener)
	add := seccompNotifAddfd{
		ID:         target.id,
		Flags:      unix.SECCOMP_ADDFD_FLAG_SETFD,
		SrcFD:      uint32(host),
		NewFD:      uint32(fd),
		NewFDFlags: target.fdFlags(fd),
	}
	if _, err := ioctlAddFD(target.listener, &add); err != nil {
		s.host.forget(cookie)
		return 0, unix.EINTR
	}
	if inProgress {
		// The installed socket finishes connecting in the target's hands.
		return 0, unix.EINPROGRESS
	}
	return 0, 0
}

// connectHost starts a connect on the non-blocking host socket. A
// non-blocking caller gets EINPROGRESS at once, as it would unconfined; a
// blocking caller waits for the handshake's outcome, or for its own exit.
func connectHost(host int, sa unix.Sockaddr, target *targetProcess, nonblocking bool) unix.Errno {
	err := unix.Connect(host, sa)
	if err == nil {
		return 0
	}
	if !errors.Is(err, unix.EINPROGRESS) {
		return errnoOf(err, unix.ECONNREFUSED)
	}
	if nonblocking {
		return unix.EINPROGRESS
	}
	fds := []unix.PollFd{{Fd: int32(host), Events: unix.POLLOUT}, {Fd: int32(target.pidfd), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(fds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return errnoOf(err, unix.ECONNREFUSED)
		}
		if fds[1].Revents != 0 {
			return unix.EINTR
		}
		if fds[0].Revents != 0 {
			break
		}
	}
	soErr, err := unix.GetsockoptInt(host, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil {
		return errnoOf(err, unix.ECONNREFUSED)
	}
	return unix.Errno(soErr)
}

// copySocketOptions carries the options a program commonly sets before
// connecting or binding to the socket that replaces its own.
func copySocketOptions(from, to int) {
	for _, opt := range []struct{ level, name int }{
		{unix.SOL_SOCKET, unix.SO_REUSEADDR},
		{unix.SOL_SOCKET, unix.SO_REUSEPORT},
		{unix.SOL_SOCKET, unix.SO_KEEPALIVE},
		{unix.IPPROTO_TCP, unix.TCP_NODELAY},
		{unix.IPPROTO_IPV6, unix.IPV6_V6ONLY},
	} {
		if v, err := unix.GetsockoptInt(from, opt.level, opt.name); err == nil {
			_ = unix.SetsockoptInt(to, opt.level, opt.name, v)
		}
	}
}

type socketInfo struct {
	domain, typ, protocol int
	nonblocking           bool
}

func describeSocket(fd int) (socketInfo, error) {
	var info socketInfo
	var err error
	if info.domain, err = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN); err != nil {
		return info, err
	}
	if info.typ, err = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil {
		return info, err
	}
	if info.protocol, err = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PROTOCOL); err != nil {
		return info, err
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return info, err
	}
	info.nonblocking = flags&unix.O_NONBLOCK != 0
	return info, nil
}

// sandboxListens reports whether a socket in the target's network namespace
// listens on, or for datagrams is bound to, port.
func sandboxListens(pid, typ int, port uint16) bool {
	tables := []string{"tcp", "tcp6"}
	if typ != unix.SOCK_STREAM {
		tables = []string{"udp", "udp6"}
	}
	want := fmt.Sprintf(":%04X", port)
	for _, table := range tables {
		f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/net/" + table)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 4 || !strings.HasSuffix(fields[1], want) {
				continue
			}
			// 0A is TCP_LISTEN; a bound datagram socket shows 07.
			if (typ == unix.SOCK_STREAM && fields[3] == "0A") || (typ != unix.SOCK_STREAM && fields[3] == "07") {
				_ = f.Close()
				return true
			}
		}
		_ = f.Close()
	}
	return false
}

// targetProcess is the calling process of one notification, opened in a way
// that cannot later refer to a different process.
type targetProcess struct {
	listener int
	id       uint64
	pid      int
	pidfd    int
	handles  *processHandles
	cache    *targetHandles
	// caller is what the calling thread's status said when it was opened.
	caller callerFacts
}

func (s *supervisor) openTarget(listener int, n seccompNotif) (*targetProcess, error) {
	// The notification names the calling thread; descriptors and memory
	// belong to its thread group.
	// Resolve the current notifying thread. A cached /proc status descriptor
	// may still refer to a task that exited before this notification.
	caller, err := callerFactsOf(int(n.PID))
	if err != nil {
		return nil, err
	}
	handles, err := s.targets.acquire(caller.tgid)
	if err != nil {
		return nil, err
	}
	t := &targetProcess{listener: listener, id: n.ID, pid: caller.tgid, pidfd: handles.pidfd, handles: handles, cache: s.targets, caller: caller}
	// The pidfd is live, so it names this thread group's process and not an
	// earlier one with its number, and the call is still pending, so the
	// thread whose status named that group is still in it.
	if !t.valid() {
		t.close()
		return nil, unix.ESRCH
	}
	return t, nil
}

func (t *targetProcess) valid() bool {
	id := t.id
	return ioctlPtr(t.listener, unix.SECCOMP_IOCTL_NOTIF_ID_VALID, unsafe.Pointer(&id)) == nil
}

func (t *targetProcess) read(addr uint64, into []byte) error {
	if len(into) == 0 {
		return nil
	}
	n, err := t.handles.readAt(t.pid, into, int64(addr))
	if err != nil || n != len(into) {
		return errors.New("short read of the target's memory")
	}
	return nil
}

func (t *targetProcess) comm() string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(t.pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// fdFlags keeps close-on-exec on a descriptor the supervisor replaces.
func (t *targetProcess) fdFlags(fd int) uint32 {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(t.pid) + "/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		value, ok := strings.CutPrefix(line, "flags:")
		if !ok {
			continue
		}
		flags, err := strconv.ParseUint(strings.TrimSpace(value), 8, 32)
		if err == nil && flags&unix.O_CLOEXEC != 0 {
			return unix.O_CLOEXEC
		}
	}
	return 0
}

func (t *targetProcess) close() {
	if t.handles != nil {
		t.cache.release(t.handles)
		t.handles = nil
	}
}

var seccompIoctl = func(fd int, req uint, arg unsafe.Pointer) (uintptr, unix.Errno) {
	r1, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg))
	return r1, errno
}

func ioctlPtr(fd int, req uint, arg unsafe.Pointer) error {
	for {
		_, errno := seccompIoctl(fd, req, arg)
		if errno == unix.EINTR && req != unix.SECCOMP_IOCTL_NOTIF_RECV {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func ioctlAddFD(fd int, add *seccompNotifAddfd) (int, error) {
	for {
		r1, errno := seccompIoctl(fd, unix.SECCOMP_IOCTL_NOTIF_ADDFD, unsafe.Pointer(add))
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		return int(r1), nil
	}
}

func rawResult(r1, _ uintptr, errno unix.Errno) (int64, unix.Errno) {
	if errno != 0 {
		return 0, errno
	}
	return int64(r1), 0
}

// errnoOf extracts the errno to answer with; fallback when err carries none.
func errnoOf(err error, fallback unix.Errno) unix.Errno {
	if err == nil {
		return 0
	}
	var errno unix.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return fallback
}
