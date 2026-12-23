package confine_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveSocketRequestLive(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sock") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "live.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "net.Listen", err)
	t.Cleanup(func() { _ = ln.Close() })

	grant, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "ResolveSocketRequest", err)
	if grant.ApprovedPath != sockPath {
		t.Fatalf("approved = %q want %q", grant.ApprovedPath, sockPath)
	}
	resolved, err := filepath.EvalSymlinks(sockPath)
	testutil.FailErr(t, "EvalSymlinks", err)
	if grant.ResolvedPath != resolved {
		t.Fatalf("resolved = %q want %q", grant.ResolvedPath, resolved)
	}
}

func TestRevalidateSocketGrantChanged(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sock") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "net.Listen", err)

	grant, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "ResolveSocketRequest", err)
	ctx, scope := socketref.WithScope(t.Context())
	defer scope.Close()
	grant, err = confine.CaptureSocketGrant(ctx, grant)
	testutil.FailErr(t, "capture reviewed command socket", err)
	testutil.FailErr(t, "RevalidateSocketGrant", confine.RevalidateSocketGrant(grant))

	_ = ln.Close()
	_ = os.Remove(sockPath)
	if err := confine.RevalidateSocketGrant(grant); err == nil {
		t.Fatal("expected changed error after socket removal")
	}
}

func TestResolveSocketRequestNegativeBoundaries(t *testing.T) {
	dir := t.TempDir()

	// Negative: relative / invalid syntax rejected with SocketResolveInvalid.
	if _, err := confine.ResolveSocketRequest("relative.sock"); err == nil {
		t.Fatal("ResolveSocketRequest accepted relative path")
	} else {
		var se *confine.SocketResolveError
		if !errors.As(err, &se) || se.Code != confine.SocketResolveInvalid {
			t.Fatalf("relative path err = %v, want SocketResolveInvalid", err)
		}
	}

	// Negative: missing path rejected with SocketResolveNotFound.
	if _, err := confine.ResolveSocketRequest(filepath.Join(dir, "absent.sock")); err == nil {
		t.Fatal("ResolveSocketRequest accepted missing path")
	} else {
		var se *confine.SocketResolveError
		if !errors.As(err, &se) || se.Code != confine.SocketResolveNotFound {
			t.Fatalf("missing path err = %v, want SocketResolveNotFound", err)
		}
	}

	// Negative: regular file rejected with SocketResolveNotSocket.
	reg := filepath.Join(dir, "plain.txt")
	testutil.FailErr(t, "write plain file", os.WriteFile(reg, []byte("not a socket"), 0o600))
	if _, err := confine.ResolveSocketRequest(reg); err == nil {
		t.Fatal("ResolveSocketRequest accepted regular file")
	} else {
		var se *confine.SocketResolveError
		if !errors.As(err, &se) || se.Code != confine.SocketResolveNotSocket {
			t.Fatalf("regular file err = %v, want SocketResolveNotSocket", err)
		}
	}
}
