package fspath_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// requireFoldingFilesystem skips when the volume under dir is case-sensitive,
// where ~/.ssh and ~/.SSH are different directories.
func requireFoldingFilesystem(t *testing.T, dir string) {
	t.Helper()
	if !fspath.FoldsCase(dir) {
		t.Skip("case-sensitive filesystem: a case-variant spelling is a different file here")
	}
}

func TestFoldsCaseMatchesTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "Probe")
	testutil.FailErr(t, "seed probe file", os.WriteFile(name, []byte("x"), 0o600))

	_, statErr := os.Stat(filepath.Join(dir, "probe"))
	// The probe must agree with what the filesystem actually answered.
	if got, want := fspath.FoldsCase(dir), statErr == nil; got != want {
		t.Fatalf("FoldsCase = %v, but stat of the flipped spelling succeeded = %v", got, want)
	}
}

func TestPathAtOrUnderFoldsCaseWhereTheFilesystemDoes(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(filepath.Join(dir, ".ssh"), 0o700))
	requireFoldingFilesystem(t, dir)

	root := filepath.Join(dir, ".ssh")
	variant := filepath.Join(dir, ".SSH", "id_rsa")
	if !fspath.PathAtOrUnder(variant, root) {
		t.Fatalf("PathAtOrUnder(%q, %q) = false, want true", variant, root)
	}
	if !fspath.PathEqual(filepath.Join(dir, ".SSH"), root) {
		t.Fatal("PathEqual must fold a case-variant spelling of the same directory")
	}
}

// Two spellings name one place wherever the filesystem opens the same folder
// for both.
func TestPlacesAreComparedAsTheFilesystemComparesThem(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Second", "caf\u00e9", "STRASSE"} {
		root := filepath.Join(dir, name)
		testutil.FailErr(t, "create folder", os.Mkdir(root, 0o755))
		made, err := os.Stat(root)
		testutil.FailErr(t, "read folder", err)
		for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name), "cafe\u0301"} {
			other := filepath.Join(dir, spelling)
			info, err := os.Stat(other)
			if err != nil || !os.SameFile(made, info) || !fspath.FoldsCase(dir) && other != root {
				continue
			}
			if rel, ok := fspath.RelUnder(filepath.Join(other, "Key"), root); !ok || rel != "Key" || !fspath.PathEqual(other, root) {
				t.Errorf("%q opens %q, yet the path below is %q, %v", spelling, name, rel, ok)
			}
		}
	}
}

func TestPathAtOrUnderRejectsUnrelatedPaths(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, ".ssh")
	for _, p := range []string{
		filepath.Join(dir, ".sshkeys", "id_rsa"),
		filepath.Join(dir, "ssh"),
		filepath.Join(dir, "other"),
	} {
		if fspath.PathAtOrUnder(p, root) {
			t.Errorf("PathAtOrUnder(%q, %q) = true, want false", p, root)
		}
	}
}

func TestPathEqualAndAtOrUnderPreserveEdgeWhitespace(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "a")
	trailing := filepath.Join(dir, "a ")
	leading := filepath.Join(dir, " a")

	if fspath.PathEqual(plain, trailing) || fspath.PathEqual(plain, leading) {
		t.Fatalf("PathEqual must not trim edge whitespace: %q vs %q / %q", plain, trailing, leading)
	}
	if fspath.PathAtOrUnder(filepath.Join(trailing, "child"), plain) {
		t.Fatalf("PathAtOrUnder must not treat %q child as under %q", trailing, plain)
	}
	if !fspath.PathAtOrUnder(filepath.Join(trailing, "child"), trailing) {
		t.Fatalf("PathAtOrUnder must match child under %q", trailing)
	}
}
