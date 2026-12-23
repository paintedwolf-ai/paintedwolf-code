//go:build !linux

package fzfhost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnixSocketListenerUnsupportedPlatformPreservesTCP(t *testing.T) {
	dir := shortSocketDir(t)
	sockPath := filepath.Join(dir, "unsupported.sock")
	sentinel := []byte("untouched-on-non-linux")
	testutil.FailErr(t, "write sentinel file", os.WriteFile(sockPath, sentinel, 0o600))

	_, err := startHostListener(context.Background(), hostListenerConfig{
		Addr: fzf.HostListenAddr{Sock: sockPath},
	})
	var ref *RefusalError
	if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Reason != "unix_socket_unsupported_platform" {
		t.Fatalf("expected FZF_LISTEN_REFUSED/unix_socket_unsupported_platform, got %v", err)
	}
	got, readErr := os.ReadFile(sockPath)
	testutil.FailErr(t, "read untouched sentinel", readErr)
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("sentinel modified: got %q, want %q", got, sentinel)
	}

	// Normal TCP listener continues to work independently on non-Linux hosts.
	tcpListener, tcpErr := startHostListener(context.Background(), hostListenerConfig{
		Addr: fzf.HostListenAddr{Host: "127.0.0.1", Port: 0},
	})
	testutil.FailErr(t, "start tcp listener on non-linux", tcpErr)
	if tcpListener.addr == "" {
		t.Fatal("expected non-empty bound TCP address")
	}
	testutil.FailErr(t, "close tcp listener", tcpListener.Close())
}
