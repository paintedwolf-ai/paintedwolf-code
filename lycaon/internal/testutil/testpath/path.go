// Package testpath locates fixtures and source files in the tested checkout.
package testpath

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Go starts each test in its package directory. Resolve the checkout before
// tests can change directories, even when the compiler omitted absolute paths.
var moduleRoot = findModuleRoot()

func findModuleRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		module := filepath.Join(dir, "lycaon")
		if regular(filepath.Join(module, "go.mod")) && regular(filepath.Join(dir, "Taskfile.yml")) {
			return module
		}
		parent := filepath.Dir(dir)
		if dir == parent {
			return ""
		}
		dir = parent
	}
}

func regular(name string) bool {
	info, err := os.Stat(name)
	return err == nil && info.Mode().IsRegular()
}

// ModuleRoot returns the absolute directory containing this checkout's go.mod.
func ModuleRoot() string {
	if moduleRoot == "" {
		panic("find repository checkout: Taskfile.yml and lycaon/go.mod not found")
	}
	return moduleRoot
}

// ModuleRelative maps a runtime frame to the same slash path with and without
// -trimpath. Frames belonging to other modules cannot identify a producer.
func ModuleRelative(root, file string) (string, bool) {
	if filepath.IsAbs(file) {
		name, err := filepath.Rel(root, file)
		if err != nil || !filepath.IsLocal(name) {
			return "", false
		}
		return filepath.ToSlash(name), true
	}
	name, ok := strings.CutPrefix(file, "github.com/lycaon/lycaon/")
	if !ok || !fs.ValidPath(name) || strings.Contains(name, "\\") {
		return "", false
	}
	return name, true
}

// CallerFile returns the absolute source path of the calling fixture.
func CallerFile() string {
	_, file, _, ok := runtime.Caller(1)
	name, local := ModuleRelative(ModuleRoot(), file)
	if !ok || !local {
		panic("test source outside module: " + file)
	}
	return filepath.Join(ModuleRoot(), filepath.FromSlash(name))
}
