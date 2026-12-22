package sessions

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const (
	// maxTransientRepairs bounds automatic full repair passes after an initial
	// transient storage or unclassified failure before requiring deliberate retry.
	maxTransientRepairs     = 2
	defaultTransientBackoff = 50 * time.Millisecond
)

type credentialFailureKind uint8

const (
	credentialFailureNone credentialFailureKind = iota
	credentialFailureDenied
	credentialFailureOversized
	credentialFailureCoverage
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

func (i *credentialIndex) transientRetryBackoff() time.Duration {
	if i.transientBackoff > 0 {
		return i.transientBackoff
	}
	return defaultTransientBackoff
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
				root.full = true
				root.fullReq = credentialFullRequest{reason: reasonFullRequested, cause: "probe_recovered"}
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
		root.full = true
		root.fullReq = credentialFullRequest{reason: reasonFullRequested, cause: "probe_recovered"}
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
	if errors.Is(root.err, errCredentialCoverageLost) {
		return &projectroot.CoverageIssue{
			Message:   fmt.Sprintf("File watcher coverage was lost while screening project root %q. Model requests and tools that require screening are paused. Retry once filesystem watching stabilizes.", root.label),
			Reason:    projectroot.CoverageReasonCoverageLost,
			Retryable: true,
			Cause:     errCredentialCoverageLost,
		}
	}
	if errors.Is(root.err, errCredentialCoverageUnavailable) {
		return &projectroot.CoverageIssue{
			Message:   fmt.Sprintf("File watcher coverage is unavailable for project root %q. Model requests and tools that require screening are paused. Retry once filesystem watching is available.", root.label),
			Reason:    projectroot.CoverageReasonCoverageUnavail,
			Retryable: true,
			Cause:     errCredentialCoverageUnavailable,
		}
	}
	return &projectroot.CoverageIssue{
		Message:   fmt.Sprintf("Credential screening evidence could not be saved for project root %q. Model requests and tools that require screening are paused. Retry to attempt recovery.", root.label),
		Reason:    projectroot.CoverageReasonStorageFailed,
		Retryable: true,
		Cause:     projectroot.ErrCoverageStorage,
	}
}
