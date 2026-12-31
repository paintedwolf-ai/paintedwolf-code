package pathgrant

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine"
)

// MaxCanonicalPathBytes is the cross-platform canonical path length cap (D23).
// Matches macOS SBPL's string literal limit (1023 bytes) so both platforms
// refuse overlong paths with a typed error before any card is raised.
const MaxCanonicalPathBytes = 1023

// SubjectErrorCode is a stable typed reason a path request cannot form a Subject.
type SubjectErrorCode string

const (
	ErrCodeNotAbsolute   SubjectErrorCode = "path_not_absolute"
	ErrCodePathTooLong   SubjectErrorCode = "path_too_long"
	ErrCodeInvalidAccess SubjectErrorCode = "invalid_access"
)

// SubjectError is a typed refusal returned by BuildSubject before any card is built.
type SubjectError struct {
	Code   SubjectErrorCode
	Path   string
	Detail string
}

func (e *SubjectError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return fmt.Sprintf("pathgrant: %s (%s): %s", e.Code, e.Path, e.Detail)
	}
	return fmt.Sprintf("pathgrant: %s (%s)", e.Code, e.Path)
}

// SubjectErrorCodeOf extracts the typed SubjectErrorCode from err, if any.
func SubjectErrorCodeOf(err error) (SubjectErrorCode, bool) {
	var se *SubjectError
	if errors.As(err, &se) {
		return se.Code, true
	}
	return "", false
}

// IsPathTooLong reports whether err is a typed D23 path-length refusal.
func IsPathTooLong(err error) bool {
	code, ok := SubjectErrorCodeOf(err)
	return ok && code == ErrCodePathTooLong
}

// InputKind identifies the structured source of a filesystem access request (D17).
type InputKind string

const (
	InputOutputRedirect    InputKind = "output_redirect"
	InputInputRedirect     InputKind = "input_redirect"
	InputFileTool          InputKind = "file_tool"
	InputCapabilityRequest InputKind = "capability_request"
	InputBoundaryRefusal   InputKind = "boundary_refusal"
)

// SubjectRequest is the structured input to BuildSubject.
type SubjectRequest struct {
	Kind   InputKind
	Path   string
	Access Access
	// Tool names the native file tool for InputFileTool (e.g. "mkdir", "list_dir").
	Tool string
	// Exists is an optional pre-probed existence fact for InputFileTool.
	// When non-nil and false, an absent target is not probed as an existing directory.
	Exists *bool
	// Folder is true when the structured operation explicitly targets a folder
	// (e.g. a directory-typed boundary refusal).
	Folder bool
}

// Subject is the single canonical representation of what a file access card names (D2, D3, D5, D7, D8).
type Subject struct {
	Path      string   // canonical requested path
	Requested string   // agent's spelling, when different from Path
	Folder    bool     // true when the request names a folder
	Access    Access   // read or write
	Rungs     []string // Path, then each strict parent to "/"; just [Path] when Exact
	Exact     bool     // true for key material or credential store (D5)
	Create    []string // missing entries to create on approval, shallowest first (D7)
}

// BuildSubject turns a structured filesystem request into a canonical Subject.
// Canonical paths longer than MaxCanonicalPathBytes are refused with ErrCodePathTooLong (D23).
func BuildSubject(req SubjectRequest) (Subject, error) {
	access := req.Access
	switch req.Kind {
	case InputOutputRedirect:
		access = AccessWrite
	case InputInputRedirect:
		access = AccessRead
	case InputFileTool, InputCapabilityRequest, InputBoundaryRefusal:
		// The request names its access.
	}
	if !access.Valid() {
		return Subject{}, &SubjectError{
			Code:   ErrCodeInvalidAccess,
			Path:   req.Path,
			Detail: fmt.Sprintf("invalid access %q", access),
		}
	}

	raw := req.Path
	canonical := Canonical(raw)
	// Darwin can refuse the original spelling before any component is resolved.
	if canonical == "" && len(absoluteSpelling(raw)) > MaxCanonicalPathBytes {
		return Subject{}, &SubjectError{Code: ErrCodePathTooLong, Path: raw}
	}
	if canonical == "" {
		if spelled := absoluteSpelling(raw); len(spelled) > MaxCanonicalPathBytes && systemRefusesLength(spelled) {
			return Subject{}, &SubjectError{
				Code:   ErrCodePathTooLong,
				Path:   raw,
				Detail: fmt.Sprintf("path is %d bytes, maximum is %d", len(spelled), MaxCanonicalPathBytes),
			}
		}
		return Subject{}, &SubjectError{
			Code:   ErrCodeNotAbsolute,
			Path:   raw,
			Detail: "path must be absolute",
		}
	}
	if len(canonical) > MaxCanonicalPathBytes {
		return Subject{}, &SubjectError{
			Code:   ErrCodePathTooLong,
			Path:   canonical,
			Detail: fmt.Sprintf("canonical path is %d bytes, maximum is %d", len(canonical), MaxCanonicalPathBytes),
		}
	}

	var folder bool
	switch req.Kind {
	case InputOutputRedirect, InputInputRedirect:
		folder = false
	case InputFileTool:
		folder = req.Folder || isFolderFileTool(req.Tool, canonical, req.Exists)
	case InputCapabilityRequest, InputBoundaryRefusal:
		folder = req.Folder || hasTrailingSeparator(raw) || isExistingDirectory(canonical)
	default:
		folder = req.Folder
	}

	exact := false
	classified := confine.ClassifyBlockedWrite(canonical)
	switch classified.Kind {
	case confine.WriteSubjectOrdinary:
		// Ordinary paths may widen to an ancestor.
	case confine.WriteSubjectKeyMaterial:
		exact = true
	case confine.WriteSubjectCredentialStore:
		exact = true
		if grantPath := Canonical(classified.GrantPath); grantPath != "" {
			if len(grantPath) > MaxCanonicalPathBytes {
				return Subject{}, &SubjectError{
					Code:   ErrCodePathTooLong,
					Path:   grantPath,
					Detail: fmt.Sprintf("canonical grant path is %d bytes, maximum is %d", len(grantPath), MaxCanonicalPathBytes),
				}
			}
			canonical = grantPath
			if req.Kind == InputCapabilityRequest || req.Kind == InputBoundaryRefusal {
				folder = isExistingDirectory(canonical)
			}
		}
	}

	requested := ""
	if raw != canonical {
		requested = raw
	}

	rungs := buildRungs(canonical, exact)

	var create []string
	if access == AccessWrite {
		create = missingCreateEntries(canonical)
	}

	return Subject{
		Path:      canonical,
		Requested: requested,
		Folder:    folder,
		Access:    access,
		Rungs:     rungs,
		Exact:     exact,
		Create:    create,
	}, nil
}

// systemRefusesLength reports a path the system cannot look up for its length.
// macOS stops at MaxCanonicalPathBytes and Linux at 4095, so no canonical name
// exists to measure.
func systemRefusesLength(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, syscall.ENAMETOOLONG)
}

// OutputRedirectSubject builds a Subject for a shell output redirect target.
func OutputRedirectSubject(target string) (Subject, error) {
	return BuildSubject(SubjectRequest{
		Kind:   InputOutputRedirect,
		Path:   target,
		Access: AccessWrite,
	})
}

// InputRedirectSubject builds a Subject for an input redirect or sourced script target.
func InputRedirectSubject(target string) (Subject, error) {
	return BuildSubject(SubjectRequest{
		Kind:   InputInputRedirect,
		Path:   target,
		Access: AccessRead,
	})
}

// FileToolSubject builds a Subject for a native file tool read or write.
// Folder is decided from tool identity (mkdir, list_dir) or existing directory status.
func FileToolSubject(tool, path string, access Access, exists *bool) (Subject, error) {
	return BuildSubject(SubjectRequest{
		Kind:   InputFileTool,
		Tool:   tool,
		Path:   path,
		Access: access,
		Exists: exists,
	})
}

// CapabilityRequestSubject builds a Subject for a capability_request.write_root or read_path entry.
func CapabilityRequestSubject(entry string, access Access) (Subject, error) {
	return BuildSubject(SubjectRequest{
		Kind:   InputCapabilityRequest,
		Path:   entry,
		Access: access,
	})
}

// BoundaryRefusalSubject builds a Subject for a boundary refusal path.
func BoundaryRefusalSubject(path string, access Access, folder bool) (Subject, error) {
	return BuildSubject(SubjectRequest{
		Kind:   InputBoundaryRefusal,
		Path:   path,
		Access: access,
		Folder: folder,
	})
}

// CreationIsFile reports whether entry in s.Create is the target file itself
// (as opposed to a missing parent or target folder).
func (s Subject) CreationIsFile(entry string) bool {
	return !s.Folder && len(s.Create) > 0 && entry == s.Create[len(s.Create)-1]
}

// FileCreationMode returns the file mode for creating a missing file target:
// 0600 inside a key-material or credential-store floor, 0666 otherwise (subject to umask).
func (s Subject) FileCreationMode() os.FileMode {
	if s.Exact {
		return 0o600
	}
	return 0o666
}

func buildRungs(canonical string, exact bool) []string {
	if exact {
		return []string{canonical}
	}
	rungs := []string{canonical}
	for cur := canonical; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		rungs = append(rungs, parent)
		cur = parent
	}
	return rungs
}

func missingCreateEntries(canonical string) []string {
	var missing []string
	for cur := canonical; ; {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	slices.Reverse(missing)
	return missing
}

func hasTrailingSeparator(raw string) bool {
	if len(raw) <= 1 {
		return false
	}
	return strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, string(filepath.Separator))
}

func isFolderFileTool(tool, canonical string, exists *bool) bool {
	switch strings.TrimSpace(tool) {
	case "mkdir", "list_dir":
		return true
	}
	if exists != nil && !*exists {
		return false
	}
	return isExistingDirectory(canonical)
}

func isExistingDirectory(canonical string) bool {
	info, err := os.Lstat(canonical)
	return err == nil && info.IsDir()
}
