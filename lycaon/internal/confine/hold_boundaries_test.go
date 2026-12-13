package confine

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNearestExistingDirBoundary(t *testing.T) {
	if got := nearestExistingDir(""); got != "" {
		t.Fatalf("nearestExistingDir(\"\") = %q, want empty", got)
	}
	if got := nearestExistingDir("   "); got != "" {
		t.Fatalf("nearestExistingDir(spaces) = %q, want empty", got)
	}
	dir := t.TempDir()
	regFile := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(regFile, []byte("data"), 0o644))

	// Deep non-existent path under a regular file resolves back to existing parent dir, never the file.
	if got := nearestExistingDir(filepath.Join(regFile, "a", "b")); got != dir {
		t.Fatalf("nearestExistingDir(under file) = %q, want %q", got, dir)
	}
	if got := nearestExistingDir(filepath.Join(dir, "missing", "nested")); got != dir {
		t.Fatalf("nearestExistingDir(missing nested) = %q, want %q", got, dir)
	}
}

func TestResolveSocketRequestBoundaries(t *testing.T) {
	dir := t.TempDir()

	// Negative: relative / invalid syntax rejected with SocketResolveInvalid.
	if _, err := ResolveSocketRequest("relative.sock"); err == nil {
		t.Fatal("ResolveSocketRequest accepted relative path")
	} else {
		var se *SocketResolveError
		if !errors.As(err, &se) || se.Code != SocketResolveInvalid {
			t.Fatalf("relative path err = %v, want SocketResolveInvalid", err)
		}
	}

	// Negative: missing path rejected with SocketResolveNotFound.
	if _, err := ResolveSocketRequest(filepath.Join(dir, "absent.sock")); err == nil {
		t.Fatal("ResolveSocketRequest accepted missing path")
	} else {
		var se *SocketResolveError
		if !errors.As(err, &se) || se.Code != SocketResolveNotFound {
			t.Fatalf("missing path err = %v, want SocketResolveNotFound", err)
		}
	}

	// Negative: regular file rejected with SocketResolveNotSocket.
	reg := filepath.Join(dir, "plain.txt")
	testutil.FailErr(t, "write plain file", os.WriteFile(reg, []byte("not a socket"), 0o600))
	if _, err := ResolveSocketRequest(reg); err == nil {
		t.Fatal("ResolveSocketRequest accepted regular file")
	} else {
		var se *SocketResolveError
		if !errors.As(err, &se) || se.Code != SocketResolveNotSocket {
			t.Fatalf("regular file err = %v, want SocketResolveNotSocket", err)
		}
	}

	// Positive: real Unix domain socket resolves cleanly.
	sockPath := filepath.Join(dir, "app.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix socket", err)
	defer func() { _ = ln.Close() }()

	grant, err := ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "ResolveSocketRequest valid socket", err)
	if grant.ApprovedPath != sockPath || grant.ResolvedPath == "" {
		t.Fatalf("unexpected socket grant: %+v", grant)
	}
}
