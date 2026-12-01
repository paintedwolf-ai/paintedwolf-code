package sshproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/lycaon/lycaon/internal/descriptors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/githelper"
)

const (
	agentFailure           = 5
	agentRequestIdentities = 11
	agentIdentitiesAnswer  = 12
	maxAgentFrame          = 64 << 10
	maxAgentRequests       = 4
)

// WithheldAgent answers a confined Git SSH client's identity request with an
// empty list. Its peer check and socket scope match the managed Git launch.
type WithheldAgent struct {
	listener  *descriptors.UnixListener
	directory string
	binding   *githelper.Binding
	admission confine.HostService
	release   func()
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	requested atomic.Bool
}

// ServeWithheldAgent starts the empty identity service for the resolved SSH client.
func ServeWithheldAgent(ctx context.Context, git, ssh string) (*WithheldAgent, error) {
	binding, err := githelper.NewExecutableBinding(git, ssh)
	if err != nil {
		return nil, err
	}
	listener, directory, err := githelper.Listen(ctx, "empty-agent")
	if err != nil {
		return nil, err
	}
	service, release, err := confine.ServeHostSocket(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(directory)
		return nil, err
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	a := &WithheldAgent{
		listener: listener, directory: directory, binding: binding, admission: service,
		release: release, cancel: cancel, done: make(chan struct{}),
	}
	go a.serve(serviceCtx)
	context.AfterFunc(ctx, a.Close)
	return a, nil
}

func (a *WithheldAgent) HostService() confine.HostService { return a.admission }
func (a *WithheldAgent) Socket() string                   { return a.listener.Addr().String() }
func (a *WithheldAgent) Bind(pid int) error               { return a.binding.Bind(pid) }
func (a *WithheldAgent) IdentitiesRequested() bool        { return a.requested.Load() }

func (a *WithheldAgent) Close() {
	a.closeOnce.Do(func() {
		a.cancel()
		a.binding.Close()
		_ = a.listener.Close()
		<-a.done
		a.release()
		_ = os.RemoveAll(a.directory)
	})
}

func (a *WithheldAgent) serve(ctx context.Context) {
	defer close(a.done)
	defer func() { _ = a.listener.Close() }()
	for ctx.Err() == nil && !a.requested.Load() {
		conn, err := a.listener.AcceptUnix()
		if err != nil {
			return
		}
		a.servePeer(ctx, conn)
	}
}

func (a *WithheldAgent) servePeer(ctx context.Context, conn *descriptors.UnixConn) {
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	prefix, err := a.binding.Verify(ctx, conn.UnixConn, time.Now().Add(githelper.SetupDeadline))
	if err != nil {
		return
	}
	serveEmptyAgent(conn, io.MultiReader(bytes.NewReader(prefix), conn), func() { a.requested.Store(true) })
}

func serveEmptyAgent(output io.Writer, input io.Reader, witnessed func()) {
	var header [5]byte
	for range maxAgentRequests {
		if _, err := io.ReadFull(input, header[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[:4])
		if size == 0 || size > maxAgentFrame {
			return
		}
		if header[4] == agentRequestIdentities && size == 1 {
			witnessed()
			_, _ = output.Write([]byte{0, 0, 0, 5, agentIdentitiesAnswer, 0, 0, 0, 0})
			return
		}
		if _, err := io.CopyN(io.Discard, input, int64(size)-1); err != nil {
			return
		}
		if _, err := output.Write([]byte{0, 0, 0, 1, agentFailure}); err != nil {
			return
		}
	}
}
