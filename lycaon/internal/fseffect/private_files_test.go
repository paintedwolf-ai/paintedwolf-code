package fseffect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrivateFilesOwnership(t *testing.T) {
	p, err := NewPrivateFiles(5)
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = p.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Create(ctx, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write: %v", err)
	}
	path, err := p.Create(t.Context(), []byte("a\x00b"))
	testutil.FailErr(t, "create", err)
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read", err)
	if string(data) != "a\x00b" {
		t.Fatalf("argument bytes = %q", data)
	}
	if _, err := p.Create(t.Context(), []byte("xyz")); err == nil {
		t.Fatal("overcommitted quota")
	}
	outside := filepath.Join(t.TempDir(), "sentinel")
	testutil.FailErr(t, "write", os.WriteFile(outside, []byte("outside"), 0o600))
	if err := p.Remove(outside); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("outside remove: %v", err)
	}
	testutil.FailErr(t, "remove", p.Remove(path))
	_, err = p.Create(t.Context(), []byte("12345"))
	testutil.FailErr(t, "quota recovered", err)
	testutil.FailErr(t, "close", p.Close())
	if _, err := os.Lstat(p.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory remains: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("sentinel: %v", err)
	}
	if _, err := p.Create(t.Context(), nil); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("after close: %v", err)
	}
}
func TestPrivateFilesRejectSubstitutedDirectory(t *testing.T) {
	p, err := NewPrivateFiles(20)
	testutil.FailErr(t, "open", err)
	moved := p.Dir() + "-moved"
	t.Cleanup(func() { _ = p.Close(); _ = os.RemoveAll(moved); _ = os.RemoveAll(p.Dir()) })
	original, err := p.Create(t.Context(), []byte("original"))
	testutil.FailErr(t, "create", err)
	testutil.FailErr(t, "move", os.Rename(p.Dir(), moved))
	testutil.FailErr(t, "replace", os.Mkdir(p.Dir(), 0o700))
	testutil.FailErr(t, "substitute", os.WriteFile(original, []byte("untouched"), 0o600))
	if _, err := p.Create(t.Context(), []byte("leak")); !errors.Is(err, ErrPostcondition) {
		t.Fatalf("rebound write: %v", err)
	}
	if err := p.Close(); !errors.Is(err, ErrPostcondition) {
		t.Fatalf("rebound cleanup: %v", err)
	}
	got, err := os.ReadFile(original)
	testutil.FailErr(t, "check substitute", err)
	if string(got) != "untouched" {
		t.Fatalf("substitute changed: %q", got)
	}
	entries, err := os.ReadDir(moved)
	testutil.FailErr(t, "list original", err)
	if len(entries) != 0 {
		t.Fatalf("original files left: %v", entries)
	}
}

func TestPrivateFilesRejectSubstitutedEntry(t *testing.T) {
	p, err := NewPrivateFiles(1)
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = p.Close(); _ = os.RemoveAll(p.Dir()) })
	path, err := p.Create(t.Context(), []byte("a"))
	testutil.FailErr(t, "create", err)
	testutil.FailErr(t, "move original", os.Rename(path, path+"-original"))
	testutil.FailErr(t, "replace", os.WriteFile(path, []byte("replacement"), 0o600))
	if err := p.Remove(path); !errors.Is(err, ErrPostcondition) {
		t.Fatalf("substitute removal: %v", err)
	}
	if err := p.Close(); !errors.Is(err, ErrPostcondition) {
		t.Fatalf("substitute cleanup: %v", err)
	}
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read replacement", err)
	if string(got) != "replacement" {
		t.Fatalf("substitute changed: %q", got)
	}
}

func TestPrivateFilesEmptyArgumentLimit(t *testing.T) {
	p, err := NewPrivateFiles(1)
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = p.Close() })
	var last string
	for range maxPrivateFiles {
		last, err = p.Create(t.Context(), nil)
		testutil.FailErr(t, "empty placeholder", err)
	}
	if _, err := p.Create(t.Context(), nil); err == nil {
		t.Fatal("unbounded empty arguments")
	}
	testutil.FailErr(t, "free slot", p.Remove(last))
	_, err = p.Create(t.Context(), []byte("x"))
	testutil.FailErr(t, "reuse slot", err)
	testutil.FailErr(t, "close", p.Close())
}
