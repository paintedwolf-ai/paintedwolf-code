//go:build unix

package native

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func chownFile(t *testing.T, dir, path, owner string) ([]chownResult, error) {
	t.Helper()
	uid, gid, err := ResolveChownIdentities(owner, "current")
	if err != nil {
		return nil, err
	}
	return (&ChownTool{Boundary: nativefixture.Boundary(t)}).Chown(t.Context(), ChownInput{Paths: []string{path}, UID: uid, GID: gid}, nativefixture.Context(dir))
}

func TestChownToolSetsCurrentOwnership(t *testing.T) {
	tmpDir := t.TempDir()
	script := filepath.Join(tmpDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o644); err != nil {
		testutil.FailErr(t, "write script", err)
	}
	out, err := chownFile(t, tmpDir, "run.sh", "current")
	testutil.FailErr(t, "chown current", err)
	if len(out) != 1 || out[0].UIDAfter != os.Getuid() || out[0].GIDAfter != os.Getgid() {
		t.Fatalf("changed = %+v", out)
	}
}

func TestChownToolAcceptsUsername(t *testing.T) {
	u, err := user.Current()
	testutil.FailErr(t, "user.Current", err)
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "bin"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	_, err = chownFile(t, tmpDir, "bin", u.Username)
	testutil.FailErr(t, "chown username", err)
}

func TestChownToolRejectsForeignUID(t *testing.T) {
	if os.Getuid() == 65534 {
		t.Skip("effective uid is nobody")
	}
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	_, err := chownFile(t, tmpDir, "a.txt", "65534")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ChownTargetDenied {
		t.Fatalf("err = %v want CHOWN_TARGET_DENIED", err)
	}
	info, err := os.Stat(filepath.Join(tmpDir, "a.txt"))
	testutil.FailErr(t, "stat refused file", err)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Fatalf("refused chown changed the owner: %+v", info.Sys())
	}
}

func TestChownToolRejectsRootWhenNotRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	_, err := chownFile(t, tmpDir, "a.txt", "0")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ChownRootDenied {
		t.Fatalf("err = %v want CHOWN_ROOT_DENIED", err)
	}
}

func TestChownToolRejectsGitPath(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDir, ".git"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir .git", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "config"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write config", err)
	}
	_, err := chownFile(t, tmpDir, ".git/config", "current")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied || reject.Data["class"] != "config" {
		t.Fatalf("err = %v want GIT_INTERNALS_WRITE_DENIED for repository config", err)
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, ".git", "config"))
	testutil.FailErr(t, "read refused config", err)
	if string(data) != "x" {
		t.Fatalf("refused chown changed the config: %q", data)
	}
}

func TestChownToolRejectsUnknownUser(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	_, err := chownFile(t, tmpDir, "a.txt", fmt.Sprintf("lycaon-no-such-user-%d", os.Getpid()))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ChownUserUnknown {
		t.Fatalf("err = %v want CHOWN_USER_UNKNOWN", err)
	}
}
