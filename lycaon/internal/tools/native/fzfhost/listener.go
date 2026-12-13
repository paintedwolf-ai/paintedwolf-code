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
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
)

const maxListenerBodyBytes = 1 << 20

// hostListener wraps an HTTP/Unix socket listener with guaranteed cleanup.
type hostListener struct {
	server   *http.Server
	listener net.Listener
	sockPath string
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
		if l.sockPath != "" {
			_ = os.Remove(l.sockPath)
		}
	})
	return err
}

// StartHostListener creates an isolated HTTP/Unix socket listener for fzf
// --listen / --listen-unsafe with optional x-api-key authentication and
// per-request action reauthorization.
func StartHostListener(
	ctx context.Context,
	addr fzf.HostListenAddr,
	apiKey string,
	onActions func(spec string) error,
	onState func() map[string]any,
) (io.Closer, string, error) {
	var ln net.Listener
	var err error
	var sockPath string
	var boundAddr string

	var lc net.ListenConfig
	if addr.Sock != "" {
		sockPath = addr.Sock
		if _, statErr := os.Stat(sockPath); statErr == nil {
			dialer := &net.Dialer{Timeout: 200 * time.Millisecond}
			if conn, dialErr := dialer.DialContext(ctx, "unix", sockPath); dialErr == nil {
				_ = conn.Close()
				return nil, "", fmt.Errorf("socket already in use: %s", sockPath)
			}
			_ = os.Remove(sockPath)
		}
		ln, err = lc.Listen(ctx, "unix", sockPath)
		if err != nil {
			return nil, "", fmt.Errorf("listen unix %s: %w", sockPath, err)
		}
		_ = os.Chmod(sockPath, 0o600)
		boundAddr = sockPath
	} else {
		host := addr.Host
		if host == "" {
			host = "127.0.0.1"
		}
		ln, err = lc.Listen(ctx, "tcp", fmt.Sprintf("%s:%d", host, addr.Port))
		if err != nil {
			return nil, "", fmt.Errorf("listen tcp %s:%d: %w", host, addr.Port, err)
		}
		boundAddr = ln.Addr().String()
	}

	keyBytes := []byte(apiKey)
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
			if onState != nil {
				state = onState()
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
			if onActions != nil {
				if actErr := onActions(string(body)); actErr != nil {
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

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	hl := &hostListener{
		server:   srv,
		listener: ln,
		sockPath: sockPath,
		done:     make(chan struct{}),
	}

	go func() {
		defer close(hl.done)
		_ = srv.Serve(ln)
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = hl.closeWithContext(ctx)
		case <-hl.done:
		}
	}()

	return hl, boundAddr, nil
}
