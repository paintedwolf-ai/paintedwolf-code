package sessions

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/secretharvest"
)

func (i *credentialIndex) retireUnseenInScope(ctx context.Context, root *credentialRoot, rootHandle *os.Root, scope string, seen, walkedDirs map[string]bool, dirCache map[string]map[string]struct{}, stats *credentialStepStats, batch *credentialBatch) error {
	// Snapshot known paths before staging deletions so failures retain uncommitted
	// entries for the next full reconciliation.
	lowerScope := strings.ToLower(scope)
	var toRetire []string
	for known := range root.known {
		if seen[known] {
			continue
		}
		if scope == "." || known == scope || strings.HasPrefix(known, scope+"/") {
			toRetire = append(toRetire, known)
			continue
		}
		// Check potential case-alias or case-only rename against the admitted root
		// outside the index mutex so distinct case-sensitive siblings are preserved
		// while renamed aliases on case-insensitive volumes are retired cleanly.
		lowerKnown := strings.ToLower(known)
		if lowerKnown == lowerScope || strings.HasPrefix(lowerKnown, lowerScope+"/") {
			retire, err := i.shouldRetireCaseAlias(ctx, root, rootHandle, known, seen, walkedDirs, dirCache, stats)
			if err != nil {
				return err
			}
			if retire {
				toRetire = append(toRetire, known)
			}
		}
	}
	for _, known := range toRetire {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: known}, false); err != nil {
			return err
		}
	}
	return nil
}

// shouldRetireCaseAlias verifies against rootHandle whether a previously known
// path either disappeared or was replaced by a different-case spelling of the
// same file in seen. Any non-ErrNotExist lookup or ReadDir error is propagated
// so uncertain reconciliation blocks readiness rather than silently retiring or
// leaving stale membership.
func (i *credentialIndex) shouldRetireCaseAlias(ctx context.Context, root *credentialRoot, rootHandle *os.Root, known string, seen, walkedDirs map[string]bool, dirCache map[string]map[string]struct{}, stats *credentialStepStats) (bool, error) {
	if i.onAnchoredHook != nil {
		i.onAnchoredHook("before_alias_lookup", known)
	}
	knownInfo, err := anchoredLstatByComponents(rootHandle, known)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if knownInfo.Mode()&os.ModeSymlink != 0 || !knownInfo.Mode().IsRegular() {
		return true, nil
	}
	parentRel := filepath.ToSlash(filepath.Dir(known))
	for seenPath := range seen {
		if seenPath == known || !strings.EqualFold(seenPath, known) {
			continue
		}
		seenInfo, statErr := anchoredLstatByComponents(rootHandle, seenPath)
		if errors.Is(statErr, fs.ErrNotExist) {
			return false, errCredentialIdentityMismatch
		}
		if statErr != nil {
			return false, statErr
		}
		if !os.SameFile(knownInfo, seenInfo) {
			continue
		}
		// If the parent directory was already enumerated during this traversal
		// and known was not seen, its exact spelling is proven absent without
		// re-reading ancestor directories.
		if walkedDirs[parentRel] {
			return true, nil
		}
		exists, existsErr := i.exactSpellingExistsInRoot(ctx, root, rootHandle, known, dirCache, stats)
		if existsErr != nil {
			return false, existsErr
		}
		if !exists {
			return true, nil
		}
	}
	return false, nil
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

func (i *credentialIndex) exactSpellingExistsInRoot(ctx context.Context, root *credentialRoot, rootHandle *os.Root, rel string, dirCache map[string]map[string]struct{}, stats *credentialStepStats) (bool, error) {
	segments := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	cur := rootHandle
	ownCur := false
	defer func() {
		if ownCur && cur != nil {
			_ = cur.Close()
		}
	}()
	curRel := "."
	for idx, seg := range segments {
		names, err := i.listAnchoredDirNames(ctx, root, cur, curRel, stats, dirCache)
		if err != nil {
			return false, qualifyAnchoredPathError(curRel, err)
		}
		if _, found := names[seg]; !found {
			return false, nil
		}
		if idx == len(segments)-1 {
			return true, nil
		}
		if curRel == "." {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		nextRoot, _, err := openVerifiedChildDir(cur, seg)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, qualifyAnchoredPathError(curRel, err)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return true, nil
}

// listAnchoredDirNames returns the exact entry names in dirRoot, reusing
// dirCache across multiple targeted candidates in the same batch so a wide
// parent directory is enumerated at most once per batch. Every real directory
// enumeration is counted, respects ctx cancellation, and reports nonempty
// ReadDir batches via reportWorkUnit.
func (i *credentialIndex) listAnchoredDirNames(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	dirRel string,
	stats *credentialStepStats,
	dirCache map[string]map[string]struct{},
) (map[string]struct{}, error) {
	if dirCache != nil {
		if cached, ok := dirCache[dirRel]; ok {
			return cached, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()
	root.directories.Add(1)
	root.counts.totalDirectories.Add(1)
	if stats != nil {
		stats.directories.Add(1)
	}
	names := map[string]struct{}{}
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			names[entry.Name()] = struct{}{}
		}
		if len(entries) > 0 {
			i.reportWorkUnit(root, uint64(len(entries)))
		}
		if errors.Is(readErr, io.EOF) {
			if dirCache != nil {
				dirCache[dirRel] = names
			}
			return names, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

// resolveCanonicalTargetedPath resolves the actual on-disk spelling of a
// targeted path (both ancestor directories and final segment) using cached
// anchored parent listings. Exact matches return immediately; a unique
// case-folded match resolves to the on-disk spelling so old-spelling-only
// deliveries still harvest the renamed file or directory and retire stale
// keys; ambiguous multi-match spellings fail closed with
// errCredentialIdentityMismatch.
func (i *credentialIndex) resolveCanonicalTargetedPath(
	ctx context.Context,
	root *credentialRoot,
	rootHandle *os.Root,
	rel string,
	dirCache map[string]map[string]struct{},
	stats *credentialStepStats,
) (canonicalRel, canonicalLeaf string, found bool, err error) {
	segments := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	cur := rootHandle
	ownCur := false
	defer func() {
		if ownCur && cur != nil {
			_ = cur.Close()
		}
	}()
	curRel := "."
	resolved := make([]string, 0, len(segments))
	for idx, seg := range segments {
		names, listErr := i.listAnchoredDirNames(ctx, root, cur, curRel, stats, dirCache)
		if listErr != nil {
			return "", "", false, qualifyAnchoredPathError(curRel, listErr)
		}
		chosen := ""
		if _, exact := names[seg]; exact {
			chosen = seg
		} else {
			var matches []string
			for name := range names {
				if strings.EqualFold(name, seg) {
					matches = append(matches, name)
				}
			}
			if len(matches) == 0 {
				return "", "", false, nil
			}
			if len(matches) > 1 {
				return "", "", false, errCredentialIdentityMismatch
			}
			chosen = matches[0]
		}
		resolved = append(resolved, chosen)
		if idx == len(segments)-1 {
			return strings.Join(resolved, "/"), chosen, true, nil
		}
		if curRel == "." {
			curRel = chosen
		} else {
			curRel = curRel + "/" + chosen
		}
		nextRoot, _, childErr := openVerifiedChildDir(cur, chosen)
		if childErr != nil {
			if errors.Is(childErr, fs.ErrNotExist) {
				return "", "", false, nil
			}
			return "", "", false, qualifyAnchoredPathError(curRel, childErr)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return "", "", false, nil
}
