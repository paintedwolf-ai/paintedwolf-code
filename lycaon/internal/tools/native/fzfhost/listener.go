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

const (
	maxListenerBodyBytes       = 1 << 20
	listenerAuthorityPollDelay = 50 * time.Millisecond
)

// HostListenerConfig configures an isolated HTTP/Unix socket listener for fzf.
type HostListenerConfig struct {
	Addr           fzf.HostListenAddr
	APIKey         string
	CheckAuthority func(ctx context.Context, boundAddr fzf.HostListenAddr) error
	OnActions      func(spec string) error
	OnState        func() map[string]any
}

// hostListener wraps an HTTP/Unix socket listener with held-parent identity-verified cleanup.
type hostListener struct {
	server     *http.Server
	listener   net.Listener
	heldSocket *unixsocket.HeldSocketParent
	done       chan struct{}
	once       sync.Once
}

func (l *hostListener) Close() error {
	return l.closeWithContext(context.Background())
}

func (l *hostListener) closeWithContext(parent context.Context) error {
	var err error
	l.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer cancel()
		shutdownErr := l.server.Shutdown(ctx)
		_ = l.listener.Close()
		<-l.done
		cleanupErr := l.cleanupOwnedSocket()
		err = errors.Join(shutdownErr, cleanupErr)
	})
	return err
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

func buildHostListenerHandler(cfg HostListenerConfig, boundHostAddr fzf.HostListenAddr, onRevoked func()) http.Handler {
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
		if cfg.CheckAuthority != nil {
			if authErr := cfg.CheckAuthority(r.Context(), boundHostAddr); authErr != nil {
				http.Error(w, authErr.Error(), http.StatusForbidden)
				go onRevoked()
				return
			}
		}
		switch r.Method {
		case http.MethodGet:
			state := map[string]any{}
			if cfg.OnState != nil {
				state = cfg.OnState()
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
			if cfg.OnActions != nil {
				if actErr := cfg.OnActions(string(body)); actErr != nil {
					var ref *RefusalError
					if errors.As(actErr, &ref) {
						http.Error(w, actErr.Error(), http.StatusForbidden)
						return
					}
					http.Error(w, actErr.Error(), http.StatusBadRequest)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

// StartHostListener creates an isolated HTTP/Unix socket listener for fzf
// --listen / --listen-unsafe with optional x-api-key authentication, live
// authority checks on both GET and POST, idle revocation shutdown, and
// identity-verified Unix socket cleanup.
func StartHostListener(ctx context.Context, cfg HostListenerConfig) (io.Closer, string, error) {
	bound, err := bindHostListenerEndpoint(ctx, cfg.Addr)
	if err != nil {
		return nil, "", err
	}

	if cfg.CheckAuthority != nil {
		if authErr := cfg.CheckAuthority(ctx, bound.boundHostAddr); authErr != nil {
			_ = bound.ln.Close()
			if bound.heldSocket != nil {
				remErr := bound.heldSocket.RemoveOwned()
				closeErr := bound.heldSocket.Close()
				return nil, "", errors.Join(authErr, remErr, closeErr)
			}
			return nil, "", authErr
		}
	}

	var hl *hostListener
	srv := &http.Server{
		Handler: buildHostListenerHandler(cfg, bound.boundHostAddr, func() {
			_ = hl.closeWithContext(ctx)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	hl = &hostListener{
		server:     srv,
		listener:   bound.ln,
		heldSocket: bound.heldSocket,
		done:       make(chan struct{}),
	}

	go func() {
		defer close(hl.done)
		_ = srv.Serve(bound.ln)
	}()

	go watchListenerAuthority(ctx, hl, cfg.CheckAuthority, bound.boundHostAddr)

	return hl, bound.boundAddr, nil
}

func watchListenerAuthority(
	ctx context.Context,
	hl *hostListener,
	check func(context.Context, fzf.HostListenAddr) error,
	boundHostAddr fzf.HostListenAddr,
) {
	if check == nil {
		select {
		case <-ctx.Done():
			_ = hl.closeWithContext(ctx)
		case <-hl.done:
		}
		return
	}
	ticker := time.NewTicker(listenerAuthorityPollDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = hl.closeWithContext(ctx)
			return
		case <-hl.done:
			return
		case <-ticker.C:
			if authErr := check(ctx, boundHostAddr); authErr != nil {
				_ = hl.closeWithContext(ctx)
				return
			}
		}
	}
}
