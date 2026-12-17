package projectroot

import (
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/fseffect"
	"io"
	"io/fs"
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
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return &CoverageDenied{root: root, rel: rel}
	}
	return nil
}

func (e *CoverageDenied) Error() string    { return "part of the attached project root cannot be read" }
func (e *CoverageDenied) Unwrap() error    { return fs.ErrPermission }
func (e *CoverageDenied) RootPath() string { return e.root }

// AccessChanged probes the failed entry without reading file contents. A
// successful probe triggers a complete scan, which alone restores readiness.
func (e *CoverageDenied) AccessChanged() bool {
	f, err := fseffect.OpenRead(fseffect.Location{Root: e.root, Rel: filepath.ToSlash(e.rel)})
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	_, err = f.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

func (e *CoverageDenied) Message(label, consequence string) string {
	return fmt.Sprintf("Part of project root %q cannot be read. %s Restore read access or attach a narrower readable folder.", label, consequence)
}

// CoverageReason names why credential coverage is incomplete. Rejections carry
// it to the model as coverage_reason, so its values are agent-public.
type CoverageReason string

const (
	CoverageReasonPermissionDenied    CoverageReason = "permission_denied"
	CoverageReasonOversizedFile       CoverageReason = "oversized_file"
	CoverageReasonCoverageLost        CoverageReason = "coverage_lost"
	CoverageReasonCoverageUnavailable CoverageReason = "coverage_unavailable"
	CoverageReasonStorageFailed       CoverageReason = "storage_failed"
)

var (
	ErrCoverageLost        = errors.New("credential watcher coverage lost")
	ErrCoverageUnavailable = errors.New("credential watcher coverage unavailable")
	ErrCoverageOversized   = errors.New("credential file exceeds size limit")
	ErrCoverageStorage     = errors.New("credential evidence storage unavailable")
)

// CoverageIssue carries only the user-facing description of incomplete coverage.
type CoverageIssue struct {
	Message   string
	Reason    CoverageReason
	Retryable bool
	Cause     error
}

func (e *CoverageIssue) Error() string { return e.Message }

func (e *CoverageIssue) Unwrap() error { return e.Cause }
