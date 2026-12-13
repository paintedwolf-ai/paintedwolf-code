package fzfhost

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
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

// hostListener wraps an HTTP/Unix socket listener with identity-verified cleanup.
type hostListener struct {
	server   *http.Server
	listener net.Listener
	sockPath string
	sockInfo os.FileInfo
	parentID string
	done     chan struct{}
	once     sync.Once
}

func (l *hostListener) Close() error {
	return l.closeWithContext(context.Background())
}

func (l *hostListener) closeWithContext(parent context.Context) error {
	var err error
	l.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer cancel()
		err = l.server.Shutdown(ctx)
		_ = l.listener.Close()
		<-l.done
		l.cleanupOwnedSocket()
	})
	return err
}

// cleanupOwnedSocket removes the Unix socket only when both the parent
// directory identity and the socket inode/device identity still match the
// exact socket bound by this listener.
func (l *hostListener) cleanupOwnedSocket() {
	if l.sockPath == "" || l.sockInfo == nil {
		return
	}
	curParentID, err := reviewedParentIdentity(filepath.Dir(l.sockPath))
	if err != nil || curParentID != l.parentID {
		return
	}
	curInfo, err := os.Lstat(l.sockPath)
	if err != nil {
		return
	}
	if curInfo.Mode()&os.ModeSocket == 0 {
		return
	}
	if !os.SameFile(l.sockInfo, curInfo) {
		return
	}
	_ = os.Remove(l.sockPath)
}

type boundListener struct {
	ln            net.Listener
	sockPath      string
	sockInfo      os.FileInfo
	parentID      string
	boundAddr     string
	boundHostAddr fzf.HostListenAddr
}

func bindHostListenerEndpoint(ctx context.Context, addr fzf.HostListenAddr) (boundListener, error) {
	var lc net.ListenConfig
	if addr.Sock != "" {
		sockPath := addr.Sock
		parentDir := filepath.Dir(sockPath)
		pInfo, pErr := os.Lstat(parentDir)
		if pErr != nil {
			return boundListener{}, fmt.Errorf("stat socket parent %s: %w", parentDir, pErr)
		}
		if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			return boundListener{}, &RefusalError{
				Code:   "FZF_LISTEN_REFUSED",
				Effect: "listen",
				Reason: "socket_parent_invalid",
				Detail: fmt.Sprintf("socket parent %q must be a real directory", parentDir),
			}
		}
		parentID, err := reviewedParentIdentity(parentDir)
		if err != nil {
			return boundListener{}, fmt.Errorf("identify socket parent %s: %w", parentDir, err)
		}
		// Never delete pre-existing occupants (regular files, symlinks, or sockets).
		if _, lstatErr := os.Lstat(sockPath); lstatErr == nil {
			return boundListener{}, &RefusalError{
				Code:   "FZF_LISTEN_REFUSED",
				Effect: "listen",
				Reason: "socket_path_occupied",
				Detail: fmt.Sprintf("socket path %q already exists", sockPath),
			}
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return boundListener{}, fmt.Errorf("stat socket path %s: %w", sockPath, lstatErr)
		}

		ln, err := lc.Listen(ctx, "unix", sockPath)
		if err != nil {
			return boundListener{}, fmt.Errorf("listen unix %s: %w", sockPath, err)
		}
		if ul, ok := ln.(*net.UnixListener); ok {
			// Disable stdlib name-based unlink so Close never removes a replaced occupant.
			ul.SetUnlinkOnClose(false)
		}
		sockInfo, err := os.Lstat(sockPath)
		if err != nil || sockInfo.Mode()&os.ModeSocket == 0 {
			_ = ln.Close()
			return boundListener{}, &RefusalError{
				Code:   "FZF_LISTEN_REFUSED",
				Effect: "listen",
				Reason: "socket_identity_unverified",
				Detail: fmt.Sprintf("bound path %q is not a verified socket", sockPath),
			}
		}
		return boundListener{
			ln:            ln,
			sockPath:      sockPath,
			sockInfo:      sockInfo,
			parentID:      parentID,
			boundAddr:     sockPath,
			boundHostAddr: fzf.HostListenAddr{Sock: sockPath},
		}, nil
	}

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
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(state)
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
			if bound.sockPath != "" && bound.sockInfo != nil {
				(&hostListener{sockPath: bound.sockPath, sockInfo: bound.sockInfo, parentID: bound.parentID}).cleanupOwnedSocket()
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
		server:   srv,
		listener: bound.ln,
		sockPath: bound.sockPath,
		sockInfo: bound.sockInfo,
		parentID: bound.parentID,
		done:     make(chan struct{}),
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
