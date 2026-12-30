package confine

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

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
