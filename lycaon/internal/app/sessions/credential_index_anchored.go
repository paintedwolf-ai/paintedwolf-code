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
	"golang.org/x/text/unicode/norm"
)

func foldedNormalizedPath(p string) string {
	return strings.ToLower(norm.NFC.String(p))
}

// targetedSpellingCache retains only the exact or case-folded entry names that
// match requested targeted paths (and overlapping known paths) in one batch.
// Full and recursive walks pass a nil cache and retain zero ordinary filenames.
type targetedSpellingCache struct {
	requested       map[string]map[string]struct{}
	resolved        map[string]map[string]struct{}
	enumerated      map[string]bool
	retainedEntries int
}

func newTargetedSpellingCache(paths []string, known map[string]bool) *targetedSpellingCache {
	hasTargeted := false
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		c := filepath.ToSlash(filepath.Clean(p))
		cleaned = append(cleaned, c)
		if c != "." && c != "" {
			hasTargeted = true
		}
	}
	if !hasTargeted {
		return nil
	}
	cache := &targetedSpellingCache{
		requested:  map[string]map[string]struct{}{},
		resolved:   map[string]map[string]struct{}{},
		enumerated: map[string]bool{},
	}
	normTargets := make([]string, 0, len(cleaned))
	for _, c := range cleaned {
		if c == "." || c == "" {
			continue
		}
		cache.addPath(c)
		normTargets = append(normTargets, foldedNormalizedPath(c))
	}
	for k := range known {
		nk := foldedNormalizedPath(k)
		for _, nt := range normTargets {
			if nk == nt || strings.HasPrefix(nk, nt+"/") || strings.HasPrefix(nt, nk+"/") {
				cache.addPath(k)
				break
			}
		}
	}
	return cache
}

func (c *targetedSpellingCache) addPath(rel string) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" {
		return
	}
	segments := strings.Split(rel, "/")
	parentRel := "."
	for _, seg := range segments {
		c.addRequested(parentRel, seg)
		if parentRel == "." {
			parentRel = seg
		} else {
			parentRel = parentRel + "/" + seg
		}
	}
}

func (c *targetedSpellingCache) addRequested(parentRel, seg string) {
	key := strings.ToLower(parentRel)
	set := c.requested[key]
	if set == nil {
		set = map[string]struct{}{}
		c.requested[key] = set
	}
	set[strings.ToLower(seg)] = struct{}{}
}

func (c *targetedSpellingCache) wantsName(parentRel, name string) bool {
	set := c.requested[strings.ToLower(parentRel)]
	if len(set) == 0 {
		return false
	}
	_, ok := set[strings.ToLower(name)]
	return ok
}

func (c *targetedSpellingCache) invalidate(parentRel string) {
	if c == nil {
		return
	}
	if prev, ok := c.resolved[parentRel]; ok {
		c.retainedEntries -= len(prev)
		delete(c.resolved, parentRel)
	}
	delete(c.enumerated, parentRel)
}

func (s credentialScanner) retireUnseenInScope(ctx context.Context, root *credentialRoot, rootHandle *os.Root, scope string, seen, walkedDirs map[string]bool, spellingCache *targetedSpellingCache, stats *credentialStepStats, batch *credentialBatch) error {
	// Snapshot known paths before staging deletions so failures retain uncommitted
	// entries for the next full reconciliation.
	normScope := foldedNormalizedPath(scope)
	var toRetire []string
	for known := range root.known {
		if seen[known] {
			continue
		}
		if scope == "." || known == scope || strings.HasPrefix(known, scope+"/") {
			toRetire = append(toRetire, known)
			continue
		}
		// Check potential case or Unicode normalization alias against the admitted
		// root outside the index mutex so distinct live entries on case-sensitive
		// or normalization-sensitive volumes are preserved while absent or renamed
		// aliases are retired cleanly.
		normKnown := foldedNormalizedPath(known)
		if normKnown == normScope || strings.HasPrefix(normKnown, normScope+"/") {
			retire, err := s.shouldRetireCaseAlias(ctx, root, rootHandle, known, seen, walkedDirs, spellingCache, stats)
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
func (s credentialScanner) shouldRetireCaseAlias(ctx context.Context, root *credentialRoot, rootHandle *os.Root, known string, seen, walkedDirs map[string]bool, spellingCache *targetedSpellingCache, stats *credentialStepStats) (bool, error) {
	if s.onAnchoredHook != nil {
		s.onAnchoredHook("before_alias_lookup", known)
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
	normKnown := foldedNormalizedPath(known)
	for seenPath := range seen {
		if seenPath == known || foldedNormalizedPath(seenPath) != normKnown {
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
		exists, existsErr := s.exactSpellingExistsInRoot(ctx, root, rootHandle, known, spellingCache, stats)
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

func (s credentialScanner) exactSpellingExistsInRoot(ctx context.Context, root *credentialRoot, rootHandle *os.Root, rel string, spellingCache *targetedSpellingCache, stats *credentialStepStats) (bool, error) {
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
		names, err := s.listTargetedDirMatches(ctx, root, cur, curRel, seg, stats, spellingCache)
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

// listTargetedDirMatches returns only the on-disk entry names in dirRoot that
// match requested targeted segments for dirRel. Ordinary filenames are discarded
// as each ReadDir batch streams so wide directories do not retain unrelated
// names, while repeated targeted lookups in the same batch share one listing.
func (s credentialScanner) listTargetedDirMatches(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	dirRel, wantSeg string,
	stats *credentialStepStats,
	cache *targetedSpellingCache,
) (map[string]struct{}, error) {
	if cache != nil {
		cache.addRequested(dirRel, wantSeg)
		if cache.enumerated[dirRel] {
			return cache.resolved[dirRel], nil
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
	wantLower := strings.ToLower(wantSeg)
	matched := map[string]struct{}{}
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			name := entry.Name()
			if cache != nil {
				if cache.wantsName(dirRel, name) {
					matched[name] = struct{}{}
				}
			} else if strings.ToLower(name) == wantLower {
				matched[name] = struct{}{}
			}
		}
		if len(entries) > 0 {
			s.reportWork(root, uint64(len(entries)))
		}
		if errors.Is(readErr, io.EOF) {
			if cache != nil {
				cache.resolved[dirRel] = matched
				cache.enumerated[dirRel] = true
				cache.retainedEntries += len(matched)
			}
			return matched, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

// resolveSegmentByIdentity handles a segment whose anchored lookup succeeded
// but did not match the cached exact/case-folded listing (for example a
// Unicode normalization alias such as NFC vs NFD, or a stale cached listing).
// It invalidates any cached parent listing, streams the directory freshly, and
// matches by verified file identity (os.SameFile). Unresolved or ambiguous
// lookups fail closed with errCredentialIdentityMismatch.
func (s credentialScanner) resolveSegmentByIdentity(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	dirRel, seg string,
	stats *credentialStepStats,
	cache *targetedSpellingCache,
) (string, error) {
	cache.invalidate(dirRel)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	expectedInfo, err := dirRoot.Lstat(seg)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", errCredentialIdentityMismatch
		}
		return "", qualifyAnchoredPathError(dirRel, err)
	}
	if expectedInfo.Mode()&os.ModeSymlink != 0 {
		return "", errCredentialIdentityMismatch
	}
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return "", qualifyAnchoredPathError(dirRel, err)
	}
	defer func() { _ = dirFile.Close() }()
	root.directories.Add(1)
	root.counts.totalDirectories.Add(1)
	if stats != nil {
		stats.directories.Add(1)
	}
	var matches []string
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			if entry.Type() != 0 && entry.IsDir() != expectedInfo.IsDir() {
				continue
			}
			info, statErr := dirRoot.Lstat(entry.Name())
			if statErr != nil {
				if errors.Is(statErr, fs.ErrNotExist) {
					continue
				}
				return "", qualifyAnchoredPathError(dirRel, statErr)
			}
			if info.Mode()&os.ModeSymlink == 0 && os.SameFile(expectedInfo, info) {
				matches = append(matches, entry.Name())
			}
		}
		if len(entries) > 0 {
			s.reportWork(root, uint64(len(entries)))
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", qualifyAnchoredPathError(dirRel, readErr)
		}
	}
	if len(matches) == 0 {
		return "", errCredentialIdentityMismatch
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	// Multiple entries share the same inode (hard links); accept only an exact
	// or unique case-folded match, otherwise fail closed.
	var folded []string
	for _, m := range matches {
		if m == seg {
			return m, nil
		}
		if strings.EqualFold(m, seg) {
			folded = append(folded, m)
		}
	}
	if len(folded) == 1 {
		return folded[0], nil
	}
	return "", errCredentialIdentityMismatch
}

// resolveCanonicalTargetedPath resolves the actual on-disk spelling of a
// targeted path (both ancestor directories and final segment) after
// openAnchoredTarget has already succeeded. Exact or unique case-folded matches
// resolve from the bounded targeted cache; misses (such as Unicode NFC/NFD
// aliases or stale cached listings) fall back to verified identity resolution.
// Unresolved or ambiguous paths always fail closed with
// errCredentialIdentityMismatch rather than silently retiring.
func (s credentialScanner) resolveCanonicalTargetedPath(
	ctx context.Context,
	root *credentialRoot,
	rootHandle *os.Root,
	rel string,
	spellingCache *targetedSpellingCache,
	stats *credentialStepStats,
) (canonicalRel, canonicalLeaf string, err error) {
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
		names, listErr := s.listTargetedDirMatches(ctx, root, cur, curRel, seg, stats, spellingCache)
		if listErr != nil {
			return "", "", qualifyAnchoredPathError(curRel, listErr)
		}
		var chosen string
		if _, exact := names[seg]; exact {
			chosen = seg
		} else {
			var matches []string
			for name := range names {
				if strings.EqualFold(name, seg) {
					matches = append(matches, name)
				}
			}
			switch len(matches) {
			case 1:
				chosen = matches[0]
			case 0:
				idName, idErr := s.resolveSegmentByIdentity(ctx, root, cur, curRel, seg, stats, spellingCache)
				if idErr != nil {
					return "", "", idErr
				}
				chosen = idName
			default:
				return "", "", errCredentialIdentityMismatch
			}
		}
		resolved = append(resolved, chosen)
		if idx == len(segments)-1 {
			return strings.Join(resolved, "/"), chosen, nil
		}
		if curRel == "." {
			curRel = chosen
		} else {
			curRel = curRel + "/" + chosen
		}
		nextRoot, _, childErr := openVerifiedChildDir(cur, chosen)
		if childErr != nil {
			if errors.Is(childErr, fs.ErrNotExist) {
				return "", "", errCredentialIdentityMismatch
			}
			return "", "", qualifyAnchoredPathError(curRel, childErr)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return "", "", errCredentialIdentityMismatch
}
