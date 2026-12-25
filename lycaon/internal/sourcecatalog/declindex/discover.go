package declindex

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
)

func boundaryPath(boundary BoundaryFunc, rel string, isDir bool) string {
	if boundary == nil {
		return ""
	}
	return boundary(rel, isDir)
}

func pathVisible(pathAllowed func(string, Scope) bool, rel string, scope Scope) bool {
	if pathAllowed == nil {
		return true
	}
	return pathAllowed(rel, scope)
}

func discoveryReason(err error) IncompleteReason {
	if errors.Is(err, os.ErrPermission) {
		return ReasonPermissionDenied
	}
	return ReasonDiscoveryError
}

// discoverFilesFromRoot walks the held os.Root within the caller's admitted
// scope, ancestor, and file filters, skipping denied directories and files
// before Lstat/Open while preserving admitted directory/stat/permission errors
// in coverage rather than dropping them.
func discoverFilesFromRoot(
	ctx context.Context,
	osRoot *os.Root,
	boundary BoundaryFunc,
	subtree string,
	scope Scope,
	admits func(string) bool,
	admitsDir func(string) bool,
	pathAllowed func(string, Scope) bool,
	stampOf func(os.FileInfo) FileStamp,
	nextEntry func(context.Context, string) error,
	skipRegularLstat bool,
) ([]DiscoveredFile, []DeclarationFileError, bool, []IncompleteReason, bool, error) {
	advance := func(rel string) error {
		if nextEntry == nil {
			return ctx.Err()
		}
		if rel == "" || rel == "." {
			return nextEntry(ctx, osRoot.Name())
		}
		return nextEntry(ctx, filepath.Join(osRoot.Name(), filepath.FromSlash(rel)))
	}
	startRel := "."
	if subtree != "" && subtree != "." {
		startRel = subtree
		if !callerAdmitsDir(startRel, scope, boundary, admitsDir, pathAllowed) &&
			!callerAdmitsFile(startRel, scope, boundary, admits, admitsDir, pathAllowed) {
			return nil, nil, false, nil, false, nil
		}
	}
	if err := advance(startRel); err != nil {
		return nil, nil, false, nil, false, err
	}
	info, err := osRoot.Lstat(filepath.FromSlash(startRel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil, false, nil
		}
		return nil, []DeclarationFileError{{Path: startRel, Error: err.Error()}}, true, []IncompleteReason{discoveryReason(err)}, false, nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			rel := normalizeRelPath(startRel)
			if rel != "" && callerAdmitsFile(rel, scope, boundary, admits, admitsDir, pathAllowed) {
				return []DiscoveredFile{{
					Path:        rel,
					RevisionKey: FormatRevisionKey(info, stampOf(info)),
					Size:        info.Size(),
				}}, nil, false, nil, false, nil
			}
		}
		return nil, nil, false, nil, false, nil
	}
	if startRel != "." && !callerAdmitsDir(startRel, scope, boundary, admitsDir, pathAllowed) {
		return nil, nil, false, nil, false, nil
	}
	if startRel == "." && boundaryPath(boundary, ".", true) != "" {
		return nil, nil, false, nil, false, nil
	}

	var (
		out             []DiscoveredFile
		discErrors      []DeclarationFileError
		incomplete      bool
		reasons         []IncompleteReason
		skippedByAdmits bool
		stack           = []string{startRel}
		boundaryCache   = make(map[string]bool)
	)
	for len(stack) > 0 {
		dirRel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if err := advance(dirRel); err != nil {
			return nil, nil, false, nil, false, err
		}

		dirFile, openErr := osRoot.Open(filepath.FromSlash(dirRel))
		if openErr != nil {
			incomplete = true
			reasons = appendUniqueReason(reasons, discoveryReason(openErr))
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: openErr.Error()})
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			incomplete = true
			reasons = appendUniqueReason(reasons, discoveryReason(readErr))
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: readErr.Error()})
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
				if !callerAdmitsDir(childRel, scope, boundary, admitsDir, pathAllowed) {
					if admitsDir != nil && pathVisible(pathAllowed, childRel, scope) && boundaryPath(boundary, childRel, true) == "" {
						skippedByAdmits = true
					}
					continue
				}
				stack = append(stack, childRel)
				continue
			}
			if !callerAdmitsFileWithBoundaryCache(childRel, scope, boundary, admits, admitsDir, pathAllowed, boundaryCache) {
				if (admits != nil || admitsDir != nil) && callerAdmitsFileWithBoundaryCache(childRel, scope, boundary, nil, nil, pathAllowed, boundaryCache) {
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
			if err := advance(childRel); err != nil {
				return nil, nil, false, nil, false, err
			}
			fi, infoErr := osRoot.Lstat(filepath.FromSlash(childRel))
			if infoErr != nil {
				if errors.Is(infoErr, os.ErrNotExist) {
					continue
				}
				incomplete = true
				reasons = appendUniqueReason(reasons, discoveryReason(infoErr))
				discErrors = append(discErrors, DeclarationFileError{Path: childRel, Error: infoErr.Error()})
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

func pathAdmitted(rel string, scope Scope, boundary BoundaryFunc, pathAllowed func(string, Scope) bool) bool {
	if !pathVisible(pathAllowed, rel, scope) || boundaryPath(boundary, rel, false) != "" {
		return false
	}
	return true
}

func ancestorsAdmitted(rel string, scope Scope, boundary BoundaryFunc, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if !pathVisible(pathAllowed, dir, scope) || boundaryPath(boundary, dir, true) != "" {
			return false
		}
		if admitsDir != nil && !admitsDir(dir) {
			return false
		}
		dir = path.Dir(dir)
	}
	return true
}

func callerAdmitsDir(dirRel string, scope Scope, boundary BoundaryFunc, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	if dirRel == "" || dirRel == "." {
		return true
	}
	if !ancestorsAdmitted(dirRel, scope, boundary, admitsDir, pathAllowed) {
		return false
	}
	if !pathVisible(pathAllowed, dirRel, scope) || boundaryPath(boundary, dirRel, true) != "" {
		return false
	}
	if admitsDir != nil && !admitsDir(dirRel) {
		return false
	}
	return true
}

func policyDirAllowed(dir string, boundary BoundaryFunc, boundaryCache map[string]bool) bool {
	if boundaryCache != nil {
		if ok, cached := boundaryCache[dir]; cached {
			return ok
		}
	}
	ok := boundaryPath(boundary, dir, true) == ""
	if boundaryCache != nil {
		boundaryCache[dir] = ok
	}
	return ok
}

// callerAdmitsFileWithBoundaryCache preserves the exact ancestor-first ordering
// and per-call AdmitsDir/Admits semantics of callerAdmitsFile, caching only
// immutable policy directory boundary checks.
func callerAdmitsFileWithBoundaryCache(rel string, scope Scope, boundary BoundaryFunc, admits func(string) bool, admitsDir func(string) bool, pathAllowed func(string, Scope) bool, boundaryCache map[string]bool) bool {
	if !pathVisible(pathAllowed, rel, scope) {
		return false
	}
	if !policyDirAllowed(".", boundary, boundaryCache) {
		return false
	}
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if !pathVisible(pathAllowed, dir, scope) || !policyDirAllowed(dir, boundary, boundaryCache) {
			return false
		}
		if admitsDir != nil && !admitsDir(dir) {
			return false
		}
		dir = path.Dir(dir)
	}
	if admits != nil && !admits(rel) {
		return false
	}
	return true
}

// callerAdmitsFile checks scope, policy boundaries, ancestor directories, and leaf file admission.
func callerAdmitsFile(rel string, scope Scope, boundary BoundaryFunc, admits func(string) bool, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	if !pathAdmitted(rel, scope, boundary, pathAllowed) {
		return false
	}
	if !ancestorsAdmitted(rel, scope, boundary, admitsDir, pathAllowed) {
		return false
	}
	if admits != nil && !admits(rel) {
		return false
	}
	return true
}
