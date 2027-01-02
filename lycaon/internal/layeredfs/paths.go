package layeredfs

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// SanitizeRelPath validates a view-relative path. The root has no components.
// Spaces, including a component made entirely of spaces, belong to the name.
func SanitizeRelPath(rel string) (string, error) {
	if rel == "" {
		return ".", nil
	}
	rel = filepath.ToSlash(rel)
	if !filepath.IsLocal(rel) || filepath.ToSlash(filepath.Clean(rel)) != rel || strings.IndexByte(rel, 0) >= 0 {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	return rel, nil
}

// IsGitMetadataPath reports a path inside a repository's .git, which only private Git manages.
func IsGitMetadataPath(rel string) bool {
	rel = cleanRelPath(rel)
	if rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.HasSuffix(rel, "/.git") {
		return true
	}
	return strings.Contains(rel, "/.git/")
}

// interceptGit waits for a repository that is being prepared. No lock is held here.
func interceptGit(c *Core, interceptor GitInterceptor, qpath QualifiedPath, writeIntent bool) (GitInterceptOutcome, error) {
	for {
		outcome, err := interceptor.InterceptGitAccess(c.cfg.ViewID, qpath, writeIntent)
		var preparing *GitPreparingError
		if !errors.As(err, &preparing) {
			return outcome, err
		}
		if err := c.waitForGit(preparing, writeIntent); err != nil {
			return GitInterceptOutcome{}, err
		}
	}
}

func (c *Core) waitForGit(preparing *GitPreparingError, writeIntent bool) error {
	waiting := c.counters.gitWaiters.Add(1)
	defer c.counters.gitWaiters.Add(-1)
	if bound := c.cfg.MaxGitWaiters; bound > 0 && (writeIntent || waiting > bound) {
		return preparing
	}
	var askAgain <-chan time.Time
	if c.cfg.GitWait > 0 {
		askAgain = time.After(c.cfg.GitWait)
	}
	select {
	case <-preparing.Done:
		return nil
	case <-askAgain:
		return preparing
	case <-c.barrier.ending:
		return ErrViewReleased
	}
}

// gitAccessFor is checkGitAccess, except that looking at a .git folder does not need its repository. The
// kernel holds the folder above while it looks, so a wait here would stop everyone who uses that folder.
func gitAccessFor(c *Core, qpath QualifiedPath, writeIntent, looksOnly bool) (QualifiedPath, error) {
	if looksOnly && IsGitMetadataPath(qpath.Rel) {
		git, ok := c.cfg.GitInterceptor.(interface {
			UnpreparedRepository(viewID string, qpath QualifiedPath) (LowerEntry, bool)
		})
		if ok {
			if _, unprepared := git.UnpreparedRepository(c.cfg.ViewID, qpath); unprepared {
				return qpath, nil
			}
		}
	}
	return checkGitAccess(c, qpath, writeIntent)
}

func checkGitAccess(c *Core, qpath QualifiedPath, writeIntent bool) (QualifiedPath, error) {
	if !IsGitMetadataPath(qpath.Rel) {
		return qpath, nil
	}
	c.mu.RLock()
	_, isPrivate := c.state.pathIndex[qpath]
	interceptor := c.cfg.GitInterceptor
	allowPassthrough := c.cfg.GitAllowPassthrough
	c.mu.RUnlock()
	if isPrivate {
		return qpath, nil
	}
	if interceptor != nil {
		outcome, err := interceptGit(c, interceptor, qpath, writeIntent)
		if err != nil {
			return qpath, err
		}
		if outcome.Intercepted && outcome.RedirectRel != "" {
			rootID := outcome.RedirectRoot
			if rootID == "" {
				rootID = qpath.RootID
			}
			return QualifiedPath{RootID: rootID, Rel: cleanRelPath(outcome.RedirectRel)}, nil
		}
		if outcome.Intercepted {
			return qpath, nil
		}
	}
	if allowPassthrough {
		return qpath, nil
	}
	return qpath, ErrGitPending
}

func nodeToAttrLocked(n *privateNode) EntryAttr {
	nlink := uint32(len(n.paths)) //nolint:gosec // A node has a handful of names.
	if n.kind == EntryDirectory && nlink < 2 {
		nlink = 2
	}
	return EntryAttr{
		NodeID:     n.id,
		OriginID:   n.origin,
		Generation: n.gen,
		Layer:      LayerPrivate,
		Kind:       n.kind,
		Mode:       n.mode,
		Size:       n.size,
		ModTime:    n.mtime,
		ATime:      n.atime,
		CTime:      n.ctime,
		Nlink:      nlink,
		LinkTarget: n.flags.linkTarget,
		Xattrs:     cloneXattrs(n.xattrs),
	}
}

func parentEntryToAttr(qpath QualifiedPath, pe ParentEntry) EntryAttr {
	return EntryAttr{
		NodeID:     syntheticNodeID(qpath, 1),
		Generation: 1,
		Layer:      LayerParent,
		Kind:       pe.Kind,
		Mode:       pe.Mode,
		Size:       pe.Size,
		ModTime:    pe.ModTime,
		ATime:      pe.ModTime,
		CTime:      pe.ModTime,
		Nlink:      1,
		LinkTarget: pe.LinkTarget,
		Xattrs:     cloneXattrs(pe.Xattrs),
	}
}

func lowerEntryToAttr(qpath QualifiedPath, le LowerEntry, xattrs map[string][]byte) EntryAttr {
	nlink := le.Nlink
	if nlink == 0 {
		nlink = 1
	}
	return EntryAttr{
		NodeID:     syntheticNodeID(qpath, le.Ino),
		Generation: 1,
		Layer:      LayerTrunk,
		Kind:       le.Kind,
		Mode:       le.Mode,
		Size:       le.Size,
		ModTime:    le.ModTime,
		ATime:      le.ModTime,
		CTime:      le.ModTime,
		Nlink:      nlink,
		LinkTarget: le.LinkTarget,
		Xattrs:     xattrs,
	}
}

func syntheticNodeID(qpath QualifiedPath, ino uint64) NodeID {
	var h uint64 = 14695981039346656037
	for _, b := range []byte(qpath.RootID + ":" + qpath.Rel) {
		h ^= uint64(b)
		h *= 1099511628211
	}
	h ^= ino
	return NodeID((h & 0x7fffffffffffffff) | (1 << 62))
}
