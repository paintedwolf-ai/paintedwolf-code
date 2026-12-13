package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSymlinkTargetBounded(t *testing.T) {
	dir := t.TempDir()

	if _, err := readSymlinkTargetBounded(filepath.Join(dir, "missing"), "files/link"); err == nil {
		t.Fatal("expected error for missing staged symlink file")
	}

	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := readSymlinkTargetBounded(subDir, "files/link"); err == nil {
		t.Fatal("expected error for non-regular staged symlink file")
	}

	oversized := filepath.Join(dir, "oversized")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("a"), int(maxSymlinkTargetBytes+1)), 0o600); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	if _, err := readSymlinkTargetBounded(oversized, "files/link"); err == nil {
		t.Fatal("expected error for oversized staged symlink target")
	}

	valid := filepath.Join(dir, "valid")
	if err := os.WriteFile(valid, []byte("nested/target.txt"), 0o600); err != nil {
		t.Fatalf("write valid: %v", err)
	}
	got, err := readSymlinkTargetBounded(valid, "files/link")
	if err != nil {
		t.Fatalf("read valid symlink target: %v", err)
	}
	if string(got) != "nested/target.txt" {
		t.Fatalf("got %q, want %q", string(got), "nested/target.txt")
	}
}

func TestValidateSymlinkTargetAndIntermediateAliases(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	cases := []struct {
		name    string
		rel     string
		raw     []byte
		wantErr string
	}{
		{name: "empty", rel: "files/link", raw: nil, wantErr: "invalid"},
		{name: "nul_byte", rel: "files/link", raw: []byte("a\x00b"), wantErr: "invalid"},
		{name: "absolute", rel: "files/link", raw: []byte("/etc/passwd"), wantErr: "must be relative"},
		{name: "parent_traversal", rel: "files/sub/link", raw: []byte("../secret"), wantErr: "parent traversal"},
		{name: "valid_missing_destination", rel: "files/link", raw: []byte("future/file.txt")},
		{name: "valid_dot_target", rel: "files/link", raw: []byte(".")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSymlinkTarget(root, tc.rel, tc.raw)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}

	// Non-existent root is tolerated when the target is lexically confined.
	if err := validateSymlinkTarget(filepath.Join(root, "does-not-exist-yet"), "files/link", []byte("child.txt")); err != nil {
		t.Fatalf("validate against non-existent root: %v", err)
	}

	// Intermediate symlink resolving inside root (relative and absolute-inside-root) is allowed.
	if err := os.MkdirAll(filepath.Join(root, "files", "real"), 0o700); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	if err := os.Symlink("real", filepath.Join(root, "files", "rel-alias")); err != nil {
		t.Fatalf("symlink rel-alias: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("rel-alias/target.txt")); err != nil {
		t.Fatalf("valid relative intermediate alias rejected: %v", err)
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval root: %v", err)
	}
	if err := os.Symlink(filepath.Join(realRoot, "files", "real"), filepath.Join(root, "files", "abs-in-root")); err != nil {
		t.Fatalf("symlink abs-in-root: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("abs-in-root/target.txt")); err != nil {
		t.Fatalf("valid in-root absolute intermediate alias rejected: %v", err)
	}

	// Intermediate symlink resolving outside root is rejected.
	if err := os.Symlink(outside, filepath.Join(root, "files", "escape-alias")); err != nil {
		t.Fatalf("symlink escape-alias: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("escape-alias/pwn.txt")); err == nil || !strings.Contains(err.Error(), "outside restore root") {
		t.Fatalf("escaping intermediate alias: got %v, want outside restore root", err)
	}

	// Existing symlink containing "escape-alias/.." must follow escape-alias
	// before applying "..", matching kernel resolution instead of lexical Clean.
	if err := os.Symlink("escape-alias/../victim.txt", filepath.Join(root, "files", "alias-dotdot")); err != nil {
		t.Fatalf("symlink alias-dotdot: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("alias-dotdot")); err == nil || !strings.Contains(err.Error(), "outside restore root") {
		t.Fatalf("alias/.. escape via relative link: got %v, want outside restore root", err)
	}
	rawAbsEscapeDotDot := filepath.ToSlash(realRoot) + "/files/escape-alias/../victim.txt"
	if err := os.Symlink(rawAbsEscapeDotDot, filepath.Join(root, "files", "abs-alias-dotdot")); err != nil {
		t.Fatalf("symlink abs-alias-dotdot: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("abs-alias-dotdot")); err == nil || !strings.Contains(err.Error(), "outside restore root") {
		t.Fatalf("alias/.. escape via absolute link: got %v, want outside restore root", err)
	}

	// Legitimate in-root relative alias stepping via ".." stays allowed when
	// every intermediate component remains inside root.
	if err := os.MkdirAll(filepath.Join(root, "files", "sub"), 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.Symlink("../real/ok.txt", filepath.Join(root, "files", "sub", "inroot-parent")); err != nil {
		t.Fatalf("symlink inroot-parent: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("sub/inroot-parent")); err != nil {
		t.Fatalf("valid in-root parent alias rejected: %v", err)
	}

	// Dangling intermediate symlink with trailing ".." after missing component is rejected.
	if err := os.Symlink("missing-dir/../file.txt", filepath.Join(root, "files", "dangling-dotdot")); err != nil {
		t.Fatalf("symlink dangling-dotdot: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("dangling-dotdot")); err == nil || !strings.Contains(err.Error(), "outside restore root") {
		t.Fatalf("dangling alias/..: got %v, want outside restore root", err)
	}

	// Intermediate symlink loop hits maxSymlinkResolutionHops.
	if err := os.Symlink("loop-b", filepath.Join(root, "files", "loop-a")); err != nil {
		t.Fatalf("symlink loop-a: %v", err)
	}
	if err := os.Symlink("loop-a", filepath.Join(root, "files", "loop-b")); err != nil {
		t.Fatalf("symlink loop-b: %v", err)
	}
	if err := validateSymlinkTarget(root, "files/link", []byte("loop-a/target.txt")); err == nil || !strings.Contains(err.Error(), "resolution limit") {
		t.Fatalf("symlink loop: got %v, want resolution limit", err)
	}

	// installSymlinkAtomic rejects invalid staged target before writing destination.
	badSrc := filepath.Join(t.TempDir(), "bad-link")
	if err := os.WriteFile(badSrc, []byte("/etc/passwd"), 0o600); err != nil {
		t.Fatalf("write badSrc: %v", err)
	}
	if err := installSymlinkAtomic(root, badSrc, filepath.Join(root, "files", "bad-out"), "files/bad-out"); err == nil {
		t.Fatal("expected installSymlinkAtomic to reject absolute symlink target")
	}
}
