package website

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEmitWritesThenChecks(t *testing.T) {
	out := filepath.Join(t.TempDir(), "data", "site.yaml")
	if err := Emit(out, []byte("a: 1\n"), true); err == nil {
		t.Fatal("check passed with no output file")
	}
	if err := Emit(out, []byte("a: 1\n"), false); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := Emit(out, []byte("a: 1\n"), true); err != nil {
		t.Fatalf("check fresh output: %v", err)
	}
	if err := Emit(out, []byte("a: 2\n"), true); err == nil {
		t.Fatal("check passed on stale output")
	}
	if got, _ := os.ReadFile(out); string(got) != "a: 1\n" {
		t.Fatalf("check rewrote the output: %q", got)
	}
	blocked := filepath.Join(out, "nested.yaml")
	if err := Emit(blocked, []byte("a: 1\n"), false); err == nil {
		t.Fatal("write under a file succeeded")
	}
}
