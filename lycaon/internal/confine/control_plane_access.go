package confine

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/socketref"
)

// ControlPlaneSubject identifies host-managed state named by an exact access review.
type ControlPlaneSubject string

const (
	ControlPlaneStateTree       ControlPlaneSubject = "state_tree"
	ControlPlaneLauncher        ControlPlaneSubject = "launcher"
	ControlPlanePlacement       ControlPlaneSubject = "placement"
	ControlPlaneViewStorage     ControlPlaneSubject = "view_storage"
	ControlPlaneSocketReference ControlPlaneSubject = "socket_reference"
	ControlPlaneRawDisk         ControlPlaneSubject = "raw_disk"
	ControlPlaneProjectRecovery ControlPlaneSubject = "project_recovery"
)

// ControlPlaneAccessScope holds trusted action scope used by the existing floors.
type ControlPlaneAccessScope struct {
	Roots          []string
	View           ViewBoundary
	SessionScratch string
	SessionOutput  string
}

// ControlPlaneAccessBinding freezes the exact subject and directory entry
// presented for review. It describes an entry, without conferring authority.
type ControlPlaneAccessBinding struct {
	Path           string              `json:"path"`
	ResolvedPath   string              `json:"resolved_path"`
	Subject        ControlPlaneSubject `json:"subject"`
	Access         FilesystemAccess    `json:"access"`
	ParentIdentity string              `json:"parent_identity"`
	EntryIdentity  string              `json:"entry_identity,omitempty"`
}

// CaptureControlPlaneAccess records a reviewable regular file or special node.
// A missing file can be reviewed for creation if its parent already exists.
func CaptureControlPlaneAccess(path string, access FilesystemAccess, scope ControlPlaneAccessScope) (ControlPlaneAccessBinding, error) {
	if reason := protectedPathSyntaxReason(path); reason != "" || filepath.Clean(path) != path {
		return ControlPlaneAccessBinding{}, errors.New("control-plane access requires a clean absolute path")
	}
	if access != AccessRead && access != AccessWrite {
		return ControlPlaneAccessBinding{}, errors.New("control-plane access requires a read or write")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return ControlPlaneAccessBinding{}, err
	}
	resolved := filepath.Join(parent, filepath.Base(path))
	subject := scope.classify(resolved, access)
	if subject == "" {
		return ControlPlaneAccessBinding{}, errors.New("path is outside the control plane")
	}
	parentIdentity, err := fspath.EntryIdentity(parent)
	if err != nil {
		return ControlPlaneAccessBinding{}, err
	}
	entryIdentity, err := controlPlaneEntryIdentity(resolved, access, subject)
	if err != nil {
		return ControlPlaneAccessBinding{}, err
	}
	return ControlPlaneAccessBinding{
		Path: path, ResolvedPath: resolved, Subject: subject, Access: access,
		ParentIdentity: parentIdentity, EntryIdentity: entryIdentity,
	}, nil
}

// ReviewComplete checks the durable shape of a review. A missing regular file
// requires an explicit creation review and an already existing parent.
func (b ControlPlaneAccessBinding) ReviewComplete() bool {
	if b.Access != AccessRead && b.Access != AccessWrite {
		return false
	}
	switch b.Subject {
	case ControlPlaneStateTree, ControlPlanePlacement, ControlPlaneViewStorage, ControlPlaneProjectRecovery:
	case ControlPlaneLauncher, ControlPlaneSocketReference, ControlPlaneRawDisk:
		if b.EntryIdentity == "" {
			return false
		}
	default:
		return false
	}
	return (b.EntryIdentity != "" || b.Access == AccessWrite) && b.ParentIdentity != "" &&
		protectedPathSyntaxReason(b.Path) == "" && filepath.Clean(b.Path) == b.Path &&
		protectedPathSyntaxReason(b.ResolvedPath) == "" && filepath.Clean(b.ResolvedPath) == b.ResolvedPath
}

// Validate detects a changed subject, symlink, parent, or entry. An absent file
// becoming present also changes the reviewed identity.
func (b ControlPlaneAccessBinding) Validate(scope ControlPlaneAccessScope) error {
	actual, err := CaptureControlPlaneAccess(b.Path, b.Access, scope)
	if err != nil {
		return err
	}
	if actual != b {
		return errors.New("control-plane access target changed after review")
	}
	return nil
}

func controlPlaneEntryIdentity(path string, access FilesystemAccess, subject ControlPlaneSubject) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) && access == AccessWrite &&
			subject != ControlPlaneSocketReference && subject != ControlPlaneRawDisk && subject != ControlPlaneLauncher {
			return "", nil
		}
		return "", err
	}
	mode := info.Mode()
	match := mode.IsRegular()
	switch subject {
	case ControlPlaneSocketReference:
		match = mode&os.ModeSocket != 0
	case ControlPlaneRawDisk:
		match = mode&os.ModeDevice != 0
	}
	if !match {
		return "", errors.New("control-plane entry is not a reviewable file or device")
	}
	return fspath.EntryIdentity(path)
}

func (s ControlPlaneAccessScope) classify(resolved string, access FilesystemAccess) ControlPlaneSubject {
	if WithinSessionDirectory(resolved, s.SessionScratch) || (access == AccessRead && WithinSessionDirectory(resolved, s.SessionOutput)) {
		return ""
	}
	if executable, err := os.Executable(); err == nil && PathEqual(resolved, fspath.CanonicalPath(executable)) {
		return ControlPlaneLauncher
	}
	if pattern := socketref.ControlPlanePathPattern(); pattern != "" {
		if matched, _ := regexp.MatchString(pattern, resolved); matched {
			return ControlPlaneSocketReference
		}
	}
	if isControlPlaneRawDisk(resolved) {
		return ControlPlaneRawDisk
	}
	for _, root := range s.Roots {
		if recovery := settingsoverlay.RecoveryDir(root); recovery != "" && PathAtOrUnder(resolved, fspath.CanonicalPath(recovery)) {
			return ControlPlaneProjectRecovery
		}
	}
	viewAllowed := s.View.ReopenedPaths
	if access == AccessRead {
		viewAllowed = append(slices.Clone(viewAllowed), s.View.ReopenedReadPaths...)
	}
	if underAny(resolved, resolveEach(s.View.DeniedPaths)) && !underAny(resolved, resolveEach(viewAllowed)) {
		return ControlPlaneViewStorage
	}
	current := CurrentControlPlane()
	if !current.Contains(resolved) {
		return ""
	}
	if len(current.Tops) > 1 && underAny(resolved, current.Tops[1:]) {
		return ControlPlanePlacement
	}
	return ControlPlaneStateTree
}
