//go:build linux

// Package launchbroker is the protocol between protected processes and the
// protected launch supervisor's broker, which starts programs that must not
// run inside the protected user namespace. A request is one SOCK_SEQPACKET
// message: a JSON Request with descriptors attached in order — its call
// channel, standard input, output and error, then Request.ExtraFiles more,
// which the program receives from descriptor 3. The broker reports Events on
// the call channel and ends the program's session if the channel closes before
// the program exits, unless the request detaches the program. The broker runs
// in the launch's own mount namespace, so a path under the logical
// installation root names the running generation.
package launchbroker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// Version is the only request shape the broker accepts.
	Version = 1
	// KindStart is the default broker request that starts a host program.
	KindStart = ""
	// KindInspectPeer asks the broker to attribute a loopback peer socket to
	// one of the caller's lineage pipe handles in the initial user namespace.
	KindInspectPeer = "inspect_peer"
	// KindVerifyGitHelper asks the broker to verify a Git helper peer's
	// executable and ancestry in the initial user namespace.
	KindVerifyGitHelper = "verify_git_helper"
	// MaxRequest bounds one request's JSON.
	MaxRequest = 256 << 10
	// RequiredFiles are the call channel and the three standard streams.
	RequiredFiles = 4
	// MaxExtraFiles covers helper slots, approved sockets, session IPC, pinned inputs and supervisor pipes.
	MaxExtraFiles = 4 + 8 + 1 + 4 + 2
	// MaxPeerHandles bounds the lineage pipe handles queried in one peer lookup.
	MaxPeerHandles = 512
	// ControlSpace sizes a receive buffer for one request's descriptors.
	controlSlack = 64
)

// PeerQuery asks whether a process observable by the broker holds both the
// client side of loopback TCP (Local, Remote) and a writable end of one of
// Handles.
type PeerQuery struct {
	Local   string   `json:"local"`
	Remote  string   `json:"remote"`
	Handles []uint64 `json:"handles"`
}

// PeerMatch reports the broker's fail-closed attribution decision.
type PeerMatch struct {
	Matched bool   `json:"matched"`
	PID     int    `json:"pid,omitempty"`
	Handle  uint64 `json:"handle,omitempty"`
}

// GitHelperQuery asks the broker to verify that PeerPID runs HelperPath and
// descends from GitBinary under the served process (ServedPID, ServedStart).
type GitHelperQuery struct {
	PeerPID     int    `json:"peer_pid"`
	ServedPID   int    `json:"served_pid"`
	ServedStart int64  `json:"served_start"`
	HelperPath  string `json:"helper_path"`
	GitBinary   string `json:"git_binary"`
}

// GitHelperMatch reports the broker's fail-closed Git helper verification result.
type GitHelperMatch struct {
	Verified bool `json:"verified"`
}

// ControlSpace is the ancillary buffer a receiver needs for one request.
func ControlSpace() int {
	return unix.CmsgSpace((RequiredFiles+MaxExtraFiles)*4) + controlSlack
}

// Request asks the broker to start one program or answer one narrow peer query.
type Request struct {
	Version        int             `json:"version"`
	Kind           string          `json:"kind,omitempty"`
	Argv           []string        `json:"argv,omitempty"`
	Environment    []string        `json:"environment,omitempty"`
	Dir            string          `json:"dir,omitempty"`
	PeerQuery      *PeerQuery      `json:"peer_query,omitempty"`
	GitHelperQuery *GitHelperQuery `json:"git_helper_query,omitempty"`
	// Terminal makes the program a session leader whose controlling terminal
	// is its standard input.
	Terminal bool `json:"terminal,omitempty"`
	// Detach starts a session that may outlive its call channel and the
	// protected launch itself, such as an external desktop application.
	Detach bool `json:"detach,omitempty"`
	// ExtraFiles counts the descriptors after the standard streams.
	ExtraFiles int `json:"extra_files,omitempty"`
	// ExtraFileLayout marks inherited slots as open (1) or closed (0).
	// An omitted layout keeps every supplied slot open.
	ExtraFileLayout string `json:"extra_file_layout,omitempty"`
}

// Event is one report on a call channel.
type Event struct {
	Started   int             `json:"started,omitempty"`
	Exited    bool            `json:"exited,omitempty"`
	Code      int             `json:"code,omitempty"`
	Signal    int             `json:"signal,omitempty"`
	Error     string          `json:"error,omitempty"`
	Peer      *PeerMatch      `json:"peer,omitempty"`
	GitHelper *GitHelperMatch `json:"git_helper,omitempty"`
}

// Validate checks a request's shape.
func (r Request) Validate() error {
	if r.Version != Version {
		return errors.New("unsupported broker request version")
	}
	switch r.Kind {
	case KindStart:
		if r.PeerQuery != nil {
			return errors.New("start broker request cannot carry a peer query")
		}
		if r.GitHelperQuery != nil {
			return errors.New("start broker request cannot carry a git helper query")
		}
		return r.validateStart()
	case KindInspectPeer:
		return r.validateInspectPeer()
	case KindVerifyGitHelper:
		return r.validateVerifyGitHelper()
	default:
		return errors.New("unsupported broker request kind")
	}
}

func (r Request) validateStart() error {
	if len(r.Argv) == 0 || r.Argv[0] == "" {
		return errors.New("broker request names no program")
	}
	if !filepath.IsAbs(r.Dir) || filepath.Clean(r.Dir) != r.Dir {
		return errors.New("broker request directory must be absolute and clean")
	}
	if r.Terminal && r.Detach {
		return errors.New("detached broker request cannot claim a controlling terminal")
	}
	if r.ExtraFiles < 0 || r.ExtraFiles > MaxExtraFiles {
		return fmt.Errorf("broker request carries %d extra descriptors, at most %d", r.ExtraFiles, MaxExtraFiles)
	}
	if r.ExtraFileLayout != "" {
		if len(r.ExtraFileLayout) != r.ExtraFiles || strings.Trim(r.ExtraFileLayout, "01") != "" {
			return errors.New("broker descriptor layout must name every extra slot as open or closed")
		}
	}
	for _, value := range append(append([]string{r.Dir}, r.Argv...), r.Environment...) {
		if strings.ContainsRune(value, 0) {
			return errors.New("broker request holds a NUL byte")
		}
	}
	for _, entry := range r.Environment {
		if key, _, ok := strings.Cut(entry, "="); !ok || key == "" {
			return errors.New("broker request holds a malformed environment entry")
		}
	}
	return nil
}

func (r Request) validateInspectPeer() error {
	if len(r.Argv) != 0 || len(r.Environment) != 0 || r.Dir != "" || r.Terminal || r.Detach || r.ExtraFiles != 0 || r.ExtraFileLayout != "" || r.GitHelperQuery != nil {
		return errors.New("peer inspection broker request cannot carry launch fields")
	}
	if r.PeerQuery == nil {
		return errors.New("peer inspection broker request missing peer query")
	}
	if _, _, err := r.PeerQuery.Endpoints(); err != nil {
		return err
	}
	if len(r.PeerQuery.Handles) == 0 || len(r.PeerQuery.Handles) > MaxPeerHandles {
		return fmt.Errorf("peer inspection broker request carries %d handles, want 1..%d", len(r.PeerQuery.Handles), MaxPeerHandles)
	}
	for _, handle := range r.PeerQuery.Handles {
		if handle == 0 {
			return errors.New("peer inspection broker request carries a zero handle")
		}
	}
	return nil
}

func (r Request) validateVerifyGitHelper() error {
	if len(r.Argv) != 0 || len(r.Environment) != 0 || r.Dir != "" || r.Terminal || r.Detach || r.ExtraFiles != 0 || r.ExtraFileLayout != "" || r.PeerQuery != nil {
		return errors.New("git helper verification broker request cannot carry launch fields")
	}
	if r.GitHelperQuery == nil {
		return errors.New("git helper verification broker request missing query")
	}
	q := r.GitHelperQuery
	if q.PeerPID <= 0 || q.ServedPID <= 0 || q.ServedStart <= 0 {
		return errors.New("git helper verification requires positive peer and served process identity")
	}
	for _, p := range []string{q.HelperPath, q.GitBinary} {
		if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, 0) {
			return errors.New("git helper verification paths must be absolute and clean")
		}
	}
	return nil
}

// Endpoints parses and validates the loopback endpoints of a peer query.
func (q PeerQuery) Endpoints() (netip.AddrPort, netip.AddrPort, error) {
	local, err := netip.ParseAddrPort(q.Local)
	if err != nil || !local.Addr().IsLoopback() || local.Port() == 0 {
		return netip.AddrPort{}, netip.AddrPort{}, errors.New("peer inspection local endpoint must be loopback with non-zero port")
	}
	remote, err := netip.ParseAddrPort(q.Remote)
	if err != nil || !remote.Addr().IsLoopback() || remote.Port() == 0 {
		return netip.AddrPort{}, netip.AddrPort{}, errors.New("peer inspection remote endpoint must be loopback with non-zero port")
	}
	return local, remote, nil
}
// Decode reads one request and its descriptors from a received message. The
// descriptors are close-on-exec and owned by the caller on success; every
// one is closed on failure.
func Decode(payload, control []byte) (Request, []int, error) {
	fds := Rights(control)
	fail := func(err error) (Request, []int, error) {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		return Request{}, nil, err
	}
	var request Request
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return fail(err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fail(errors.New("broker request has trailing data"))
	}
	if err := request.Validate(); err != nil {
		return fail(err)
	}
	wantFDs := RequiredFiles + request.ExtraFiles
	if request.Kind == KindInspectPeer || request.Kind == KindVerifyGitHelper {
		wantFDs = 1
	}
	if len(fds) != wantFDs {
		return fail(fmt.Errorf("broker request carries %d descriptors, want %d", len(fds), wantFDs))
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
	}
	return request, fds, nil
}

// Rights lists the descriptors in a control message.
func Rights(control []byte) []int {
	var fds []int
	messages, err := unix.ParseSocketControlMessage(control)
	if err != nil {
		return nil
	}
	for _, message := range messages {
		if rights, err := unix.ParseUnixRights(&message); err == nil {
			fds = append(fds, rights...)
		}
	}
	return fds
}

// Send asks the broker on socket to start a program with the given standard
// streams and extra descriptors. It returns the call channel the broker
// reports on; closing it ends the program.
func Send(socket *os.File, request Request, stdin, stdout, stderr *os.File, extra ...*os.File) (*os.File, error) {
	request.Version = Version
	request.ExtraFiles = len(extra)
	if err := request.Validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if len(payload) > MaxRequest {
		return nil, errors.New("broker request exceeds its bound")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	channel := os.NewFile(uintptr(pair[0]), "broker-call")
	fds := []int{pair[1], int(stdin.Fd()), int(stdout.Fd()), int(stderr.Fd())}
	for _, file := range extra {
		fds = append(fds, int(file.Fd()))
	}
	err = unix.Sendmsg(int(socket.Fd()), payload, unix.UnixRights(fds...), nil, 0)
	runtime.KeepAlive(socket)
	runtime.KeepAlive(stdin)
	runtime.KeepAlive(stdout)
	runtime.KeepAlive(stderr)
	runtime.KeepAlive(extra)
	_ = unix.Close(pair[1])
	if err != nil {
		_ = channel.Close()
		return nil, err
	}
	return channel, nil
}

// InspectPeer asks the broker on socket whether an observable process in the
// initial user namespace holds both the client end of loopback TCP
// (local, remote) and a writable end of one of handles. Any transport, timeout,
// or protocol error fails closed.
func InspectPeer(socket *os.File, local, remote netip.AddrPort, handles []uint64) (PeerMatch, error) {
	if socket == nil {
		return PeerMatch{}, errors.New("broker socket is unavailable")
	}
	request := Request{
		Version: Version,
		Kind:    KindInspectPeer,
		PeerQuery: &PeerQuery{
			Local:   local.String(),
			Remote:  remote.String(),
			Handles: handles,
		},
	}
	if err := request.Validate(); err != nil {
		return PeerMatch{}, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return PeerMatch{}, err
	}
	if len(payload) > MaxRequest {
		return PeerMatch{}, errors.New("broker request exceeds its bound")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return PeerMatch{}, err
	}
	_ = unix.SetsockoptTimeval(pair[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2})
	channel := os.NewFile(uintptr(pair[0]), "broker-peer-query")
	defer func() { _ = channel.Close() }()
	err = unix.Sendmsg(int(socket.Fd()), payload, unix.UnixRights(pair[1]), nil, 0)
	runtime.KeepAlive(socket)
	_ = unix.Close(pair[1])
	if err != nil {
		return PeerMatch{}, err
	}
	event, err := ReadEvent(channel)
	if err != nil {
		return PeerMatch{}, err
	}
	if event.Error != "" {
		return PeerMatch{}, errors.New(event.Error)
	}
	if event.Peer == nil {
		return PeerMatch{}, nil
	}
	return *event.Peer, nil
}

// VerifyGitHelper asks the broker on socket to verify a Git helper peer's
// executable and ancestry in the initial user namespace. Any transport,
// timeout, or protocol error fails closed.
func VerifyGitHelper(socket *os.File, query GitHelperQuery) (bool, error) {
	if socket == nil {
		return false, errors.New("broker socket is unavailable")
	}
	request := Request{
		Version:        Version,
		Kind:           KindVerifyGitHelper,
		GitHelperQuery: &query,
	}
	if err := request.Validate(); err != nil {
		return false, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return false, err
	}
	if len(payload) > MaxRequest {
		return false, errors.New("broker request exceeds its bound")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	_ = unix.SetsockoptTimeval(pair[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2})
	channel := os.NewFile(uintptr(pair[0]), "broker-git-helper-verify")
	defer func() { _ = channel.Close() }()
	err = unix.Sendmsg(int(socket.Fd()), payload, unix.UnixRights(pair[1]), nil, 0)
	runtime.KeepAlive(socket)
	_ = unix.Close(pair[1])
	if err != nil {
		return false, err
	}
	event, err := ReadEvent(channel)
	if err != nil {
		return false, err
	}
	if event.Error != "" {
		return false, errors.New(event.Error)
	}
	if event.GitHelper == nil {
		return false, nil
	}
	return event.GitHelper.Verified, nil
}

// ReadEvent reads the next report from a call channel.
func ReadEvent(channel *os.File) (Event, error) {
	buf := make([]byte, 4096)
	n, err := channel.Read(buf)
	if err != nil {
		return Event{}, err
	}
	var event Event
	if err := json.Unmarshal(buf[:n], &event); err != nil {
		return Event{}, err
	}
	return event, nil
}

// SendEvent writes one report on a call channel descriptor.
func SendEvent(channel int, event Event) {
	if raw, err := json.Marshal(event); err == nil {
		_, _ = unix.Write(channel, raw)
	}
}

// CheckSocket requires a broker socket: a SOCK_SEQPACKET Unix socket. It
// returns the kernel's record of the peer that created the other end.
func CheckSocket(fd int) (*unix.Ucred, error) {
	domain, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil || domain != unix.AF_UNIX {
		return nil, errors.New("broker descriptor is not a Unix socket")
	}
	kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || kind != unix.SOCK_SEQPACKET {
		return nil, errors.New("broker descriptor is not a seqpacket socket")
	}
	peer, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || peer.Pid <= 0 {
		return nil, errors.New("broker socket has no peer")
	}
	return peer, nil
}
