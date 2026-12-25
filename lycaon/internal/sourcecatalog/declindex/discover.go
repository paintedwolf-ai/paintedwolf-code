package declindex

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
)

// admission decides which paths one caller may see. It remembers the policy's
// answer for each directory, but asks the caller's own callbacks every time so
// that a revocation between two files is respected. It is for one goroutine.
type admission struct {
	scope       Scope
	pathAllowed func(string, Scope) bool
	boundary    BoundaryFunc
	admits      func(string) bool
	admitsDir   func(string) bool
	bounded     map[string]bool
}

func (m *Manager) admission(req Query) admission {
	return admission{
		scope: req.Scope, pathAllowed: m.pathAllowed, boundary: req.Boundary,
		admits: req.Admits, admitsDir: req.AdmitsDir, bounded: make(map[string]bool),
	}
}

// fresh asks the policy again about every directory.
func (a admission) fresh() admission {
	a.bounded = make(map[string]bool)
	return a
}

// policy leaves out the caller's callbacks.
func (a admission) policy() admission {
	a.admits, a.admitsDir = nil, nil
	return a
}

func (a admission) inBounds(dir string) bool {
	if a.boundary == nil {
		return true
	}
	out, known := a.bounded[dir]
	if !known {
		out = a.boundary(dir) != ""
		a.bounded[dir] = out
	}
	return !out
}

// ancestors checks every directory above rel, so that a denied directory never
// exposes the paths below it to the caller's file callback.
func (a admission) ancestors(rel string) bool {
	for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if !a.oneDirectory(dir) {
			return false
		}
	}
	return true
}

func (a admission) oneDirectory(dir string) bool {
	return a.pathAllowed(dir, a.scope) && a.inBounds(dir) && (a.admitsDir == nil || a.admitsDir(dir))
}

func (a admission) directory(rel string) bool {
	return rel == "" || rel == "." || a.ancestors(rel) && a.oneDirectory(rel)
}

func (a admission) file(rel string) bool {
	return a.pathAllowed(rel, a.scope) && a.inBounds(".") && a.ancestors(rel) && (a.admits == nil || a.admits(rel))
}

// discoverFilesFromRoot walks the held os.Root within the caller's admitted
// scope, ancestor, and file filters, skipping denied directories and files
// before Lstat/Open while preserving admitted directory/stat/permission errors
// in coverage rather than dropping them.
func discoverFilesFromRoot(
	ctx context.Context,
	osRoot *os.Root,
	admit admission,
	subtree string,
	stampOf func(os.FileInfo) FileStamp,
	skipRegularLstat bool,
) ([]DiscoveredFile, []DeclarationFileError, bool, []string, bool, error) {
	startRel := "."
	if subtree != "" && subtree != "." {
		startRel = subtree
		if !admit.directory(startRel) && !admit.file(startRel) {
			return nil, nil, false, nil, false, nil
		}
	}
	info, err := osRoot.Lstat(filepath.FromSlash(startRel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil, false, nil
		}
		reason := "discovery_error"
		if errors.Is(err, os.ErrPermission) {
			reason = "permission_denied"
		}
		return nil, []DeclarationFileError{{Path: startRel, State: DeclarationStateError, Error: failureText(err)}}, true, []string{reason}, false, nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			rel := normalizeRelPath(startRel)
			if rel != "" && admit.file(rel) {
				return []DiscoveredFile{{
					Path:        rel,
					RevisionKey: FormatRevisionKey(info, stampOf(info)),
					Size:        info.Size(),
				}}, nil, false, nil, false, nil
			}
		}
		return nil, nil, false, nil, false, nil
	}
	if startRel != "." && !admit.directory(startRel) {
		return nil, nil, false, nil, false, nil
	}
	if startRel == "." && !admit.inBounds(".") {
		return nil, nil, false, nil, false, nil
	}

	var (
		out             []DiscoveredFile
		discErrors      []DeclarationFileError
		incomplete      bool
		reasons         []string
		skippedByAdmits bool
		stack           = []string{startRel}
		policy          = admit.policy()
	)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, nil, false, err
		}
		dirRel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		dirFile, openErr := osRoot.Open(filepath.FromSlash(dirRel))
		if openErr != nil {
			incomplete = true
			reason := "discovery_error"
			if errors.Is(openErr, os.ErrPermission) {
				reason = "permission_denied"
			}
			reasons = appendUniqueReason(reasons, reason)
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, State: DeclarationStateError, Error: failureText(openErr)})
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			incomplete = true
			reason := "discovery_error"
			if errors.Is(readErr, os.ErrPermission) {
				reason = "permission_denied"
			}
			reasons = appendUniqueReason(reasons, reason)
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, State: DeclarationStateError, Error: failureText(readErr)})
			continue
		}

		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, nil, false, err
			}
			name := d.Name()
			childRel := name
			if dirRel != "." {
				childRel = path.Join(dirRel, name)
			}
			// Never follow symlinks in the shared declaration inventory.
			if d.Type()&os.ModeSymlink != 0 {
				continue
			}
			if d.IsDir() {
				if !admit.directory(childRel) {
					if policy.directory(childRel) {
						skippedByAdmits = true
					}
					continue
				}
				stack = append(stack, childRel)
				continue
			}
			if !admit.file(childRel) {
				if policy.file(childRel) {
					skippedByAdmits = true
				}
				continue
			}
			// On a cold scan of an empty store, defer per-file Lstat to the parallel
			// scanOneFile workers (which still enforce Lstat, non-symlink, Open, and
			// SameFile checks) instead of performing N serial Lstats during discovery.
			if skipRegularLstat && d.Type().IsRegular() {
				out = append(out, DiscoveredFile{Path: childRel})
				continue
			}
			fi, infoErr := osRoot.Lstat(filepath.FromSlash(childRel))
			if infoErr != nil {
				if errors.Is(infoErr, os.ErrNotExist) {
					continue
				}
				incomplete = true
				reason := "discovery_error"
				if errors.Is(infoErr, os.ErrPermission) {
					reason = "permission_denied"
				}
				reasons = appendUniqueReason(reasons, reason)
				discErrors = append(discErrors, DeclarationFileError{Path: childRel, State: DeclarationStateError, Error: failureText(infoErr)})
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				continue
			}
			out = append(out, DiscoveredFile{
				Path:        childRel,
				RevisionKey: FormatRevisionKey(fi, stampOf(fi)),
				Size:        fi.Size(),
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, discErrors, incomplete, reasons, skippedByAdmits, nil
}
