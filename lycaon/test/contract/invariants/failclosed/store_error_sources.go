package failclosed

import (
	"go/types"
	"slices"
)

// diskFunctions are the calls of the standard library that look at the disk or
// change it by path. Calls on an open file are left out except the ones that
// describe it: a file may be a pipe or a socket.
var diskFunctions = map[string][]string{
	"os": {
		"Chmod", "Chown", "Chtimes", "Create", "CreateTemp", "Lchown", "Link", "Lstat", "Mkdir", "MkdirAll", "MkdirTemp",
		"Open", "OpenFile", "OpenInRoot", "OpenRoot", "ReadDir", "ReadFile", "Readlink", "Remove", "RemoveAll", "Rename",
		"Stat", "Symlink", "Truncate", "WriteFile",
	},
	"os.File":        {"Readdir", "ReadDir", "Readdirnames", "Stat", "Sync", "Truncate"},
	"path/filepath":  {"EvalSymlinks", "Glob", "Walk", "WalkDir"},
	"io/fs.DirEntry": {"Info"},
	"golang.org/x/sys/unix": {
		"Faccessat", "Fgetxattr", "Fstat", "Fstatat", "Fstatfs", "Getxattr", "Lgetxattr", "Lstat", "Mkdirat", "Open", "Openat",
		"Openat2", "Readlink", "Readlinkat", "Renameat", "Renameat2", "Stat", "Statfs", "Statx", "Unlinkat",
	},
}

// settledCalls end a database handle after its outcome is known; their error
// says nothing about stored data.
var settledCalls = []string{"Close", "Rollback"}

// isStoreCall reports a function of the database driver interface or of the
// disk whose error means that the store did not answer.
func isStoreCall(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || errorResult(fn.Signature()) < 0 {
		return false
	}
	pkg := fn.Pkg().Path()
	owner := pkg
	if recv := fn.Signature().Recv(); recv != nil {
		named := namedOf(recv.Type())
		if named == nil {
			return false
		}
		if pkg == "os" && named.Obj().Name() == "Root" {
			return !slices.Contains(settledCalls, fn.Name())
		}
		owner += "." + named.Obj().Name()
	}
	if pkg == "database/sql" {
		return !slices.Contains(settledCalls, fn.Name())
	}
	return slices.Contains(diskFunctions[owner], fn.Name())
}

func namedOf(t types.Type) *types.Named {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, _ := types.Unalias(t).(*types.Named)
	return named
}

var errorType = types.Universe.Lookup("error").Type()

// errorResult is the index of a signature's error result, or -1.
func errorResult(sig *types.Signature) int {
	for i := sig.Results().Len() - 1; i >= 0; i-- {
		if types.Identical(sig.Results().At(i).Type(), errorType) {
			return i
		}
	}
	return -1
}
