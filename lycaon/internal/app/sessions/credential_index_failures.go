package sessions

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const (
	// maxTransientRepairs bounds automatic full repair passes after an initial
	// transient storage or unclassified failure before requiring deliberate retry.
	maxTransientRepairs = 2
	// transientRepairBackoff spaces automatic repair passes on the index clock.
	transientRepairBackoff = 50 * time.Millisecond
)

type credentialFailureKind uint8

const (
	credentialFailureNone credentialFailureKind = iota
	credentialFailureDenied
	credentialFailureOversized
	// credentialFailureCapacity is a root whose anchor the descriptor budget
	// refused; it waits for re-admission once capacity frees.
	credentialFailureCapacity
	credentialFailureTransient
)

// credentialOversizeBlocked retains the oversized candidate path privately for
// a cheap anchored size and identity probe without leaking the path in errors.
type credentialOversizeBlocked struct {
	rootPath string
	rel      string
	limit    int64
	info     fs.FileInfo
}

func (e *credentialOversizeBlocked) Error() string {
	return "a credential file in the attached project root exceeds the parsing size limit"
}

func (e *credentialOversizeBlocked) Unwrap() error { return projectroot.ErrCoverageOversized }

// ProbeChanged checks whether the blocked oversized candidate disappeared,
// changed type, or shrank within limit using a root-anchored non-following probe.
func (e *credentialOversizeBlocked) ProbeChanged() bool {
	if e == nil || e.rootPath == "" || e.rel == "" {
		return false
	}
	rootHandle, err := os.OpenRoot(fspath.DirectoryRootPath(e.rootPath))
	if err != nil {
		return false
	}
	defer func() { _ = rootHandle.Close() }()
	info, err := anchoredLstatByComponents(rootHandle, e.rel)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return true
	}
	if info.Size() <= e.limit {
		return true
	}
	if e.info != nil && !os.SameFile(e.info, info) {
		return true
	}
	return false
}

// anchoredLstatByComponents stats rel component by component from rootHandle
// without following any intermediate or leaf symlinks.
func anchoredLstatByComponents(rootHandle *os.Root, rel string) (fs.FileInfo, error) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" {
		return rootHandle.Stat(".")
	}
	segments := strings.Split(rel, "/")
	cur := rootHandle
	ownCur := false
	defer func() {
		if ownCur && cur != nil {
			_ = cur.Close()
		}
	}()
	curRel := ""
	for idx, seg := range segments {
		if curRel == "" {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		info, err := cur.Lstat(seg)
		if err != nil {
			return nil, qualifyAnchoredPathError(curRel, err)
		}
		if idx == len(segments)-1 {
			return info, nil
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fs.ErrNotExist
		}
		nextRoot, _, err := openVerifiedChildDir(cur, seg)
		if err != nil {
			return nil, qualifyAnchoredPathError(curRel, err)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return nil, fs.ErrNotExist
}

// revalidateBlocked probes idle blocked roots outside i.mu so a restored
// permission or shrunk/removed oversized file schedules one shared full retry.
func (i *credentialIndex) revalidateBlocked(rows []db.ProjectRoots) {
	for _, row := range rows {
		i.mu.Lock()
		root := i.roots[credentialRootKey(row.ProjectID, row.ID)]
		var denied *projectroot.CoverageDenied
		var oversized *credentialOversizeBlocked
		if root != nil && root.path == row.Path && !root.withdrawn && !root.running {
			errors.As(root.err, &denied)
			errors.As(root.err, &oversized)
		}
		i.mu.Unlock()

		changed := false
		if denied != nil {
			changed = denied.AccessChanged()
		} else if oversized != nil {
			changed = oversized.ProbeChanged()
		}
		if !changed {
			continue
		}
		i.mu.Lock()
		if root != nil && !root.withdrawn {
			if (denied != nil && errors.Is(root.err, denied)) || (oversized != nil && errors.Is(root.err, oversized)) {
				root.err = nil
				root.failure.kind = credentialFailureNone
				root.ready = false
				root.requestFull(reasonProbeRecovered)
			}
		}
		i.mu.Unlock()
	}
}

// revalidateRootBlocked probes a single idle blocked root outside i.mu.
func (i *credentialIndex) revalidateRootBlocked(root *credentialRoot) bool {
	i.mu.Lock()
	var denied *projectroot.CoverageDenied
	var oversized *credentialOversizeBlocked
	if root != nil && !root.withdrawn && !root.running {
		errors.As(root.err, &denied)
		errors.As(root.err, &oversized)
	}
	i.mu.Unlock()

	changed := false
	if denied != nil {
		changed = denied.AccessChanged()
	} else if oversized != nil {
		changed = oversized.ProbeChanged()
	}
	if !changed {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if root == nil || root.withdrawn {
		return false
	}
	if (denied != nil && errors.Is(root.err, denied)) || (oversized != nil && errors.Is(root.err, oversized)) {
		root.err = nil
		root.failure.kind = credentialFailureNone
		root.ready = false
		root.requestFull(reasonProbeRecovered)
		return true
	}
	return false
}

// safeCoverageIssueForRoot projects a root's settled failure into a typed,
// sanitized CoverageIssue that never leaks raw OS errors or candidate paths.
func safeCoverageIssueForRoot(root *credentialRoot) error {
	if root == nil || root.err == nil {
		return nil
	}
	var denied *projectroot.CoverageDenied
	if errors.As(root.err, &denied) {
		return &projectroot.CoverageIssue{
			Message: credentialCoverageMessage(denied, root.label),
			Reason:  projectroot.CoverageReasonPermissionDenied,
			Cause:   denied,
		}
	}
	var oversized *credentialOversizeBlocked
	if errors.As(root.err, &oversized) {
		return &projectroot.CoverageIssue{
			Message: fmt.Sprintf("A credential file in project root %q exceeds the size limit for credential screening. Model requests and tools that require screening are paused. Reduce or remove the oversized file to continue.", root.label),
			Reason:  projectroot.CoverageReasonOversizedFile,
			Cause:   projectroot.ErrCoverageOversized,
		}
	}
	if errors.Is(root.err, projectroot.ErrCoverageUnavailable) {
		return &projectroot.CoverageIssue{
			Message:   fmt.Sprintf("Project root %q could not be opened for credential screening because too many files are open. Model requests and tools that require screening are paused. Retry in a moment.", root.label),
			Reason:    projectroot.CoverageReasonCoverageUnavailable,
			Retryable: true,
			Cause:     projectroot.ErrCoverageUnavailable,
		}
	}
	if errors.Is(root.err, projectroot.ErrCoverageStorage) {
		return &projectroot.CoverageIssue{
			Message:   fmt.Sprintf("Credential screening evidence could not be saved for project root %q. Model requests and tools that require screening are paused. Retry to attempt recovery.", root.label),
			Reason:    projectroot.CoverageReasonStorageFailed,
			Retryable: true,
			Cause:     projectroot.ErrCoverageStorage,
		}
	}
	slog.Warn("credential screening stopped without a classified cause", "project_id", root.projectID, "root_id", root.id, "error", root.err)
	return &projectroot.CoverageIssue{
		Message:   fmt.Sprintf("Credential screening could not finish for project root %q. Model requests and tools that require screening are paused. Retry to attempt recovery.", root.label),
		Reason:    projectroot.CoverageReasonScreeningIncomplete,
		Retryable: true,
		Cause:     projectroot.ErrCoverageIncomplete,
	}
}
