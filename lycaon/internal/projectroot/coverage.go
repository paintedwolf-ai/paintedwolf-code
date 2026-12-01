package projectroot

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// CoverageDenied retains the failed path privately for a cheap access probe.
// Callers can render an attachment label without formatting the OS error.
type CoverageDenied struct {
	root string
	rel  string
}

func DeniedCoverage(root string, cause error) *CoverageDenied {
	var pe *fs.PathError
	if !errors.Is(cause, fs.ErrPermission) || !errors.As(cause, &pe) {
		return nil
	}
	path := pe.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	return &CoverageDenied{root: root, rel: rel}
}

func (e *CoverageDenied) Error() string    { return "part of the attached project root cannot be read" }
func (e *CoverageDenied) Unwrap() error    { return fs.ErrPermission }
func (e *CoverageDenied) RootPath() string { return e.root }

// AccessChanged probes the failed entry without reading file contents. A
// successful probe triggers a complete scan, which alone restores readiness.
func (e *CoverageDenied) AccessChanged() bool {
	root, err := os.OpenRoot(e.root)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	defer root.Close()
	info, err := root.Stat(e.rel)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return true
	}
	f, err := root.Open(e.rel)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	if !info.IsDir() {
		return true
	}
	_, err = f.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

func (e *CoverageDenied) Message(label, consequence string) string {
	return fmt.Sprintf("Part of project root %q cannot be read. %s Restore read access or attach a narrower readable folder.", label, consequence)
}
