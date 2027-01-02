package osrefusal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Kind names which operating-system layer refused a filesystem operation,
// derived strictly from OS facts (errno, file flags, mount flags, and kernel
// access checks). When the OS does not distinguish the cause,
// KindSystemRefused is reported.
type Kind string

const (
	KindNone             Kind = ""
	KindFilePermissions  Kind = "file_permissions"
	KindSystemProtection Kind = "system_protection"
	KindSystemRefused    Kind = "system_refused"
)

// ErrRefused is the sentinel matched by errors.Is for classified OS refusals.
var ErrRefused = errors.New("operating system refused operation")

// Refusal is one classified OS-level refusal for a path.
type Refusal struct {
	Kind  Kind          `json:"kind"`
	Path  string        `json:"path,omitempty"`
	Errno syscall.Errno `json:"-"`
}

// Facts supplies the same diagnostics before approval and after execution.
func (r Refusal) Facts() map[string]any {
	return map[string]any{
		"path":                         r.Path,
		"system_refusal_kind":          string(r.Kind),
		"refused_by_file_permissions":  r.Kind == KindFilePermissions,
		"refused_by_system_protection": r.Kind == KindSystemProtection,
	}
}

// Error carries a classified OS refusal alongside the underlying error.
type Error struct {
	Refusal Refusal
	Err     error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Refusal.Path != "" {
		return fmt.Sprintf("%s (%s): %v", e.Refusal.Kind, e.Refusal.Path, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Refusal.Kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool { return target == ErrRefused }

// Classify identifies an OS-level filesystem refusal from err and optional path
// using only kernel errno and metadata facts (never opening directory contents).
func Classify(err error, path string) (Refusal, bool) {
	if err == nil {
		return Refusal{}, false
	}
	var existing *Error
	if errors.As(err, &existing) {
		return existing.Refusal, true
	}
	switch {
	case errors.Is(err, syscall.EROFS):
		return Refusal{Kind: KindSystemProtection, Path: path, Errno: syscall.EROFS}, true
	case errors.Is(err, syscall.EACCES):
		return Refusal{Kind: KindFilePermissions, Path: path, Errno: syscall.EACCES}, true
	case errors.Is(err, syscall.EPERM):
		kind := KindSystemRefused
		if filepath.IsAbs(path) {
			kind = classifyEPERM(path)
		}
		return Refusal{Kind: kind, Path: path, Errno: syscall.EPERM}, true
	case errors.Is(err, fs.ErrPermission):
		return Refusal{Kind: KindSystemRefused, Path: path}, true
	default:
		return Refusal{}, false
	}
}

// CheckCreateInDir asks the operating system (via statfs, lstat, and
// faccessat with AT_EACCESS, never opening or listing the directory) whether
// creating an entry inside parentDir is known to be refused.
func CheckCreateInDir(parentDir string) (Refusal, bool) {
	clean := filepath.Clean(parentDir)
	if clean == "" || !filepath.IsAbs(clean) {
		return Refusal{}, false
	}
	return checkCreateInDir(clean)
}

// existingMetadataPath returns path if lstat succeeds on it, or its nearest
// existing ancestor, without opening any directory contents.
func existingMetadataPath(path string) string {
	cur := filepath.Clean(path)
	if cur == "" {
		return ""
	}
	for {
		if _, err := os.Lstat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}
