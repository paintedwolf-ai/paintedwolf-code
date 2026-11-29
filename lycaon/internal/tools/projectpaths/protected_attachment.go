package projectpaths

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ErrProtectedAttachmentPath indicates that a name cannot enter exact approval
// through the current attachment set.
var ErrProtectedAttachmentPath = errors.New("expected an exact protected attachment entry")

// ResolveProtectedAttachmentPath canonicalizes one explicitly named @label/entry
// against current project attachments. Its result is a review candidate. The
// invocation gate must still bind the root and entry identities and recheck
// them when applying an approval.
func ResolveProtectedAttachmentPath(roots []projectroot.RootRef, name string, allowMissing bool) (string, projectroot.RootRef, error) {
	label, rel, qualified := strings.Cut(strings.TrimPrefix(name, "@"), "/")
	if !strings.HasPrefix(name, "@") || !qualified || label == "" || projectroot.IsVirtualRootLabel(label) ||
		rel == "." || !fs.ValidPath(rel) || strings.ContainsAny(rel, "*?[]{}\\\x00") {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	abs, root, err := projectroot.ResolveAbs(roots, "", name)
	if err != nil || root.ID == "" || root.Outside || root.External || !filepath.IsAbs(root.Path) {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	parent := filepath.Dir(abs)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || !confine.PathEqual(resolved, parent) {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	resolved = fspath.CanonicalPath(resolved)
	if resolved == "" {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	abs = filepath.Join(resolved, filepath.Base(abs))
	if !confine.PathStrictlyUnder(abs, root.Path) || !confine.PathObservationRestricted(abs) {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}

	info, err := os.Lstat(abs)
	if allowMissing && errors.Is(err, fs.ErrNotExist) {
		return abs, root, nil
	}
	if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", projectroot.RootRef{}, ErrProtectedAttachmentPath
	}
	return abs, root, nil
}
