package confine

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

func TestCommandNotFoundErrorMessage(t *testing.T) {
	err := &CommandNotFoundError{Name: "missing-bin"}
	if got := err.Error(); got != `command not found: "missing-bin"` {
		t.Fatalf("Error() = %q", got)
	}
	if !IsCommandNotFound(err) {
		t.Fatal("IsCommandNotFound direct")
	}
	if !IsCommandNotFound(errors.Join(errors.New("wrap"), err)) {
		t.Fatal("IsCommandNotFound wrapped")
	}
	if IsCommandNotFound(errors.New("other")) {
		t.Fatal("false positive")
	}
}

func asExecDenied(err error) bool {
	var denied *ExecDeniedError
	return errors.As(err, &denied)
}

func TestClassifyExecErrorAccessDenied(t *testing.T) {
	got := ClassifyExecError("./script", syscall.EACCES)
	if !asExecDenied(got) {
		t.Fatalf("EACCES = %v", got)
	}
	if got.Error() != `exec denied: "./script"` {
		t.Fatalf("Error() = %q", got)
	}
	if got := ClassifyExecError("./script", fs.ErrPermission); !asExecDenied(got) {
		t.Fatalf("fs.ErrPermission = %v", got)
	}
}

func TestClassifyExecErrorOtherStaysWrapped(t *testing.T) {
	got := ClassifyExecError("./script", syscall.ENOENT)
	if asExecDenied(got) {
		t.Fatal("ENOENT must not classify as exec denied")
	}
	if got == nil || got.Error() == `exec denied: "./script"` {
		t.Fatalf("want wrapped exec error, got %v", got)
	}
}
