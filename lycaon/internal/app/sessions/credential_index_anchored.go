package sessions

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/secretharvest"
)

func (i *credentialIndex) retireUnseenInScope(root *credentialRoot, rootHandle *os.Root, scope string, seen, walkedDirs map[string]bool, stats *credentialStepStats, batch *credentialBatch) error {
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
			retire, err := i.shouldRetireCaseAlias(root, rootHandle, known, seen, walkedDirs, stats)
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
func (i *credentialIndex) shouldRetireCaseAlias(root *credentialRoot, rootHandle *os.Root, known string, seen, walkedDirs map[string]bool, stats *credentialStepStats) (bool, error) {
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
		exists, existsErr := i.exactSpellingExistsInRoot(root, rootHandle, known, stats)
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

func (i *credentialIndex) exactSpellingExistsInRoot(root *credentialRoot, rootHandle *os.Root, rel string, stats *credentialStepStats) (bool, error) {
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
		dirFile, err := cur.Open(".")
		if err != nil {
			return false, qualifyAnchoredPathError(curRel, err)
		}
		root.directories.Add(1)
		root.counts.totalDirectories.Add(1)
		if stats != nil {
			stats.directories.Add(1)
		}
		found, readErr := dirContainsExactName(dirFile, seg)
		_ = dirFile.Close()
		if readErr != nil {
			return false, qualifyAnchoredPathError(curRel, readErr)
		}
		if !found {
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

func dirEntryHasExactName(dirRoot *os.Root, target string) (bool, error) {
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { _ = dirFile.Close() }()
	return dirContainsExactName(dirFile, target)
}

func dirContainsExactName(dirFile *os.File, target string) (bool, error) {
	for {
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			if entry.Name() == target {
				return true, nil
			}
		}
		if errors.Is(readErr, io.EOF) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
}
