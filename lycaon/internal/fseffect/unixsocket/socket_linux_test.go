//go:build linux

package unixsocket

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func shortSocketTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fsesock-*") //nolint:usetesting // short path keeps Unix sun_path under 104-byte OS limit
	testutil.FailErr(t, "mkdirtemp for socket test", err)
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.RemoveAll(dir)
	})
	return dir
}

func TestHeldSocketParentBindParentChangeAndReplacement(t *testing.T) {
	t.Run("parent_renamed_before_bind_still_binds_in_held_parent", func(t *testing.T) {
		base := shortSocketTestDir(t)
		origParent := filepath.Join(base, "a")
		movedParent := filepath.Join(base, "b")
		testutil.FailErr(t, "mkdir orig parent", os.Mkdir(origParent, 0o700))
		sockPath := filepath.Join(origParent, "held.sock")

		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		ln, err := held.ListenUnix(context.Background(), SocketBindHooks{
			BeforeBind: func() {
				testutil.FailErr(t, "rename orig parent", os.Rename(origParent, movedParent))
				testutil.FailErr(t, "create imposter orig parent", os.Mkdir(origParent, 0o700))
			},
		})
		testutil.FailErr(t, "listen unix after parent rename", err)
		defer func() { _ = ln.Close() }()

		// Bound inside the pinned parent (movedParent), never inside the imposter directory.
		if _, statErr := os.Lstat(filepath.Join(movedParent, "held.sock")); statErr != nil {
			t.Fatalf("expected socket bound in held moved parent: %v", statErr)
		}
		if _, statErr := os.Lstat(sockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("imposter parent must not receive bound socket, stat err=%v", statErr)
		}

		testutil.FailErr(t, "remove owned socket from moved parent", held.RemoveOwned())
		if _, statErr := os.Lstat(filepath.Join(movedParent, "held.sock")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected owned socket removed from moved parent, stat err=%v", statErr)
		}
	})

	t.Run("failed_nonce_proof_never_deletes_unverified_occupant", func(t *testing.T) {
		dir := shortSocketTestDir(t)
		sockPath := filepath.Join(dir, "proof.sock")

		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		sentinel := []byte("unverified-occupant-must-survive")
		var replacedPath string
		_, err = held.ListenUnix(context.Background(), SocketBindHooks{
			BeforeProof: func(stageFD int, entryName string) {
				// Replace the staged socket with an unrelated regular file before
				// identity proof runs. Proof must fail and never delete it.
				testutil.FailErr(t, "unlink staged socket for proof test", unix.Unlinkat(stageFD, entryName, 0))
				fd, openErr := unix.Openat(stageFD, entryName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, 0o600)
				testutil.FailErr(t, "create unverified occupant", openErr)
				_, wErr := unix.Write(fd, sentinel)
				testutil.FailErr(t, "write unverified occupant", wErr)
				testutil.FailErr(t, "close unverified occupant", unix.Close(fd))
				entries, readErr := os.ReadDir(dir)
				testutil.FailErr(t, "find stage dir", readErr)
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), ".s-") {
						replacedPath = filepath.Join(dir, e.Name(), entryName)
					}
				}
			},
		})
		if err == nil {
			t.Fatal("expected identity proof failure when staged entry is replaced")
		}
		if replacedPath == "" {
			t.Fatal("expected to locate replaced staged entry")
		}
		got, readErr := os.ReadFile(replacedPath)
		testutil.FailErr(t, "read surviving unverified occupant", readErr)
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("unverified occupant altered or deleted: got %q, want %q", got, sentinel)
		}
		// Target path was never published.
		if _, statErr := os.Lstat(sockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("target path must not exist after failed proof, stat err=%v", statErr)
		}
	})

	t.Run("foreign_socket_appearing_before_publish_refuses_and_cleans_staging", func(t *testing.T) {
		dir := shortSocketTestDir(t)
		sockPath := filepath.Join(dir, "race.sock")

		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		var foreignLn net.Listener
		defer func() {
			if foreignLn != nil {
				_ = foreignLn.Close()
			}
		}()

		_, err = held.ListenUnix(context.Background(), SocketBindHooks{
			BeforePublish: func() {
				var lc net.ListenConfig
				var listenErr error
				foreignLn, listenErr = lc.Listen(context.Background(), "unix", sockPath)
				testutil.FailErr(t, "bind foreign socket during publish window", listenErr)
			},
		})
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist when foreign socket appears before publish, got %v", err)
		}

		// Foreign socket must remain intact and zero temporary .s-* staging dirs may leak.
		info, lstatErr := os.Lstat(sockPath)
		testutil.FailErr(t, "lstat foreign socket", lstatErr)
		if info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("expected foreign socket preserved, got mode %v", info.Mode())
		}
		entries, readErr := os.ReadDir(dir)
		testutil.FailErr(t, "readdir after failed publish", readErr)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".s-") {
				t.Fatalf("leaked staging dir %q after failed publish", e.Name())
			}
		}
	})

	t.Run("removal_failure_is_propagated_not_discarded", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permission check")
		}
		base := shortSocketTestDir(t)
		dir := filepath.Join(base, "ro")
		testutil.FailErr(t, "mkdir ro dir", os.Mkdir(dir, 0o700))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		sockPath := filepath.Join(dir, "failrm.sock")
		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		ln, err := held.ListenUnix(context.Background())
		testutil.FailErr(t, "listen unix", err)
		defer func() { _ = ln.Close() }()

		// Deny write permission on parent directory so quarantine/unlink must fail.
		testutil.FailErr(t, "chmod dir read-only", os.Chmod(dir, 0o500))
		if rmErr := held.RemoveOwned(); rmErr == nil {
			t.Fatal("expected RemoveOwned error in read-only parent directory, got nil")
		}

		// Restore write permission and verify cleanup succeeds.
		testutil.FailErr(t, "restore dir writable", os.Chmod(dir, 0o700))
		testutil.FailErr(t, "remove owned after chmod restore", held.RemoveOwned())
	})
}

func TestHeldSocketParentDirectoryReplacementRaceRestore(t *testing.T) {
	dir := shortSocketTestDir(t)
	sockPath := filepath.Join(dir, "dirrace.sock")
	unrelatedPath := filepath.Join(dir, "unrelated.txt")
	unrelatedBody := []byte("preserve-unrelated-sibling")
	testutil.FailErr(t, "write unrelated sibling", os.WriteFile(unrelatedPath, unrelatedBody, 0o600))

	held, err := OpenSocketParent(sockPath)
	testutil.FailErr(t, "open socket parent", err)
	defer func() { _ = held.Close() }()

	ln, err := held.ListenUnix(context.Background())
	testutil.FailErr(t, "listen unix", err)
	defer func() { _ = ln.Close() }()

	nestedBody := []byte("directory-entry-must-survive-rename-noreplace-restore")
	held.beforeQuarantine = func() {
		// Replace the socket with a directory containing a file right after the
		// fast pre-check and before RENAME_NOREPLACE moves it into quarantine.
		testutil.FailErr(t, "remove owned socket before race", os.Remove(sockPath))
		testutil.FailErr(t, "create replacement dir", os.Mkdir(sockPath, 0o700))
		testutil.FailErr(t, "write nested file", os.WriteFile(filepath.Join(sockPath, "keep.txt"), nestedBody, 0o600))
	}

	testutil.FailErr(t, "RemoveOwned must restore directory replacement cleanly", held.RemoveOwned())

	info, lstatErr := os.Lstat(sockPath)
	testutil.FailErr(t, "lstat restored directory", lstatErr)
	if !info.IsDir() {
		t.Fatalf("expected restored directory at %s, got mode %v", sockPath, info.Mode())
	}
	gotNested, readErr := os.ReadFile(filepath.Join(sockPath, "keep.txt"))
	testutil.FailErr(t, "read restored nested file", readErr)
	if !bytes.Equal(gotNested, nestedBody) {
		t.Fatalf("nested file altered: got %q, want %q", gotNested, nestedBody)
	}
	gotUnrelated, readErr := os.ReadFile(unrelatedPath)
	testutil.FailErr(t, "read untouched unrelated sibling", readErr)
	if !bytes.Equal(gotUnrelated, unrelatedBody) {
		t.Fatalf("unrelated sibling altered: got %q, want %q", gotUnrelated, unrelatedBody)
	}
	entries, readDirErr := os.ReadDir(dir)
	testutil.FailErr(t, "readdir after directory restore", readDirErr)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".s-") {
			t.Fatalf("leaked quarantine dir %q after restore", e.Name())
		}
	}
}
