package fzfhost

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/fseffect/unixsocket"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const maxListenerBodyBytes = 1 << 20

var errListenerWithdrawn = errors.New("permission to listen has ended")

// hostListenerConfig configures an isolated HTTP/Unix socket listener for fzf.
// WatchAuthority calls back whenever CheckAuthority can have started to refuse.
type hostListenerConfig struct {
	Addr           fzf.HostListenAddr
	APIKey         string
	CheckAuthority func(ctx context.Context, boundAddr fzf.HostListenAddr) error
	WatchAuthority func(ended func()) (stop func())
	OnActions      func(spec string) error
	OnState        func() map[string]any
}

// hostListener wraps an HTTP/Unix socket listener with held-parent identity-verified cleanup.
type hostListener struct {
	server     *http.Server
	listener   net.Listener
	addr       string
	heldSocket *unixsocket.HeldSocketParent
	stopWatch  func()
	done       chan struct{}
	once       sync.Once
	closeErr   error

	// serving orders requests against withdrawal: a request holds it for reading
	// from its authority check until it has acted.
	serving   sync.RWMutex
	withdrawn bool
}

// admit runs act while the listener is still authorized, and otherwise answers
// the request with the refusal.
func (l *hostListener) admit(w http.ResponseWriter, r *http.Request, check func(context.Context) error, act func()) bool {
	l.serving.RLock()
	defer l.serving.RUnlock()
	err := errListenerWithdrawn
	if !l.withdrawn {
		err = check(r.Context())
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		l.withdraw()
		return false
	}
	act()
	return true
}

// end withdraws the listener and returns once no request can act any more.
func (l *hostListener) end() {
	l.withdraw()
	l.serving.Lock()
	l.withdrawn = true
	l.serving.Unlock()
}

// withdraw stops accepting connections and drops the idle ones before it
// returns. It never waits for a request, so a request may call it.
func (l *hostListener) withdraw() {
	l.server.SetKeepAlivesEnabled(false)
	_ = l.listener.Close()
}

func (l *hostListener) Close() error {
	return l.closeWithContext(context.Background())
}

func (l *hostListener) closeWithContext(parent context.Context) error {
	l.once.Do(func() {
		l.stopWatch()
		_ = l.listener.Close()
		<-l.done
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer cancel()
		shutdownErr := l.server.Shutdown(ctx)
		if shutdownErr != nil {
			shutdownErr = errors.Join(shutdownErr, l.server.Close())
		}
		l.closeErr = errors.Join(shutdownErr, l.cleanupOwnedSocket())
	})
	return l.closeErr
}

// cleanupOwnedSocket quarantines and unlinks the Unix socket strictly through
// the held parent directory fd and verified (dev, ino) identity, propagating
// any removal or descriptor close failure.
func (l *hostListener) cleanupOwnedSocket() error {
	if l.heldSocket == nil {
		return nil
	}
	removeErr := l.heldSocket.RemoveOwned()
	closeErr := l.heldSocket.Close()
	return errors.Join(removeErr, closeErr)
}

type boundListener struct {
	ln            net.Listener
	heldSocket    *unixsocket.HeldSocketParent
	boundAddr     string
	boundHostAddr fzf.HostListenAddr
}

func bindHostListenerEndpoint(ctx context.Context, addr fzf.HostListenAddr) (boundListener, error) {
	if addr.Sock != "" {
		sockPath := addr.Sock
		held, err := unixsocket.OpenSocketParent(sockPath)
		if err != nil {
			if errors.Is(err, unixsocket.ErrUnixSocketOwnershipUnsupported) {
				return boundListener{}, &RefusalError{
					Code:   policycode.FzfListenRefused,
					Effect: "listen",
					Reason: "unix_socket_unsupported_platform",
					Detail: err.Error(),
				}
			}
			if errors.Is(err, os.ErrExist) {
				return boundListener{}, &RefusalError{
					Code:   policycode.FzfListenRefused,
					Effect: "listen",
					Reason: "socket_path_occupied",
					Detail: fmt.Sprintf("socket path %q already exists", sockPath),
				}
			}
			return boundListener{}, &RefusalError{
				Code:   policycode.FzfListenRefused,
				Effect: "listen",
				Reason: "socket_parent_invalid",
				Detail: err.Error(),
			}
		}

		ln, err := held.ListenUnix(ctx)
		if err != nil {
			closeErr := held.Close()
			if errors.Is(err, os.ErrExist) {
				return boundListener{}, &RefusalError{
					Code:   policycode.FzfListenRefused,
					Effect: "listen",
					Reason: "socket_path_occupied",
					Detail: errors.Join(err, closeErr).Error(),
				}
			}
			return boundListener{}, errors.Join(fmt.Errorf("listen unix %s: %w", sockPath, err), closeErr)
		}
		return boundListener{
			ln:            ln,
			heldSocket:    held,
			boundAddr:     sockPath,
			boundHostAddr: fzf.HostListenAddr{Sock: sockPath},
		}, nil
	}

	var lc net.ListenConfig
	host := addr.Host
	if host == "" {
		host = "127.0.0.1"
	}
	ln, err := lc.Listen(ctx, "tcp", fmt.Sprintf("%s:%d", host, addr.Port))
	if err != nil {
		return boundListener{}, fmt.Errorf("listen tcp %s:%d: %w", host, addr.Port, err)
	}
	boundPort := addr.Port
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		boundPort = tcpAddr.Port
	}
	return boundListener{
		ln:            ln,
		boundAddr:     ln.Addr().String(),
		boundHostAddr: fzf.HostListenAddr{Host: host, Port: boundPort},
	}, nil
}

func (l *hostListener) handler(cfg hostListenerConfig, check func(context.Context) error) http.Handler {
	keyBytes := []byte(cfg.APIKey)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if len(keyBytes) > 0 {
			got := []byte(r.Header.Get("x-api-key"))
			if subtle.ConstantTimeCompare(got, keyBytes) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		switch r.Method {
		case http.MethodGet:
			state := map[string]any{}
			if !l.admit(w, r, check, func() {
				if cfg.OnState != nil {
					state = cfg.OnState()
				}
			}) {
				return
			}
			payload, err := literaljson.Marshal(state)
			if err != nil {
				http.Error(w, "invalid listener state", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(payload, '\n'))
		case http.MethodPost:
			body, readErr := io.ReadAll(io.LimitReader(r.Body, maxListenerBodyBytes+1))
			if readErr != nil {
				http.Error(w, "read body failed", http.StatusBadRequest)
				return
			}
			if len(body) > maxListenerBodyBytes {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			var actErr error
			if !l.admit(w, r, check, func() {
				if cfg.OnActions != nil {
					actErr = cfg.OnActions(string(body))
				}
			}) {
				return
			}
			if actErr != nil {
				status := http.StatusBadRequest
				var ref *RefusalError
				if errors.As(actErr, &ref) {
					status = http.StatusForbidden
				}
				http.Error(w, actErr.Error(), status)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

// startHostListener creates an isolated HTTP/Unix socket listener for fzf
// --listen / --listen-unsafe with optional x-api-key authentication, authority
// checks on both GET and POST, closure when that authority is withdrawn, and
// identity-verified Unix socket cleanup.
func startHostListener(ctx context.Context, cfg hostListenerConfig) (*hostListener, error) {
	bound, err := bindHostListenerEndpoint(ctx, cfg.Addr)
	if err != nil {
		return nil, err
	}
	hl := &hostListener{
		listener:   bound.ln,
		addr:       bound.boundAddr,
		heldSocket: bound.heldSocket,
		stopWatch:  func() {},
		done:       make(chan struct{}),
	}
	check := func(checkCtx context.Context) error {
		if cfg.CheckAuthority == nil {
			return nil
		}
		return cfg.CheckAuthority(checkCtx, bound.boundHostAddr)
	}
	hl.server = &http.Server{Handler: hl.handler(cfg, check), ReadHeaderTimeout: 5 * time.Second}
	// Watching starts before the first check, so no withdrawal falls between them.
	if cfg.WatchAuthority != nil {
		hl.stopWatch = cfg.WatchAuthority(func() {
			if check(ctx) != nil {
				hl.end()
			}
		})
	}
	if authErr := check(ctx); authErr != nil {
		hl.stopWatch()
		return nil, errors.Join(authErr, bound.ln.Close(), hl.cleanupOwnedSocket())
	}

	go func() {
		defer close(hl.done)
		_ = hl.server.Serve(bound.ln)
	}()
	go func() {
		select {
		case <-ctx.Done():
		case <-hl.done:
		}
		_ = hl.closeWithContext(ctx)
	}()
	return hl, nil
}
