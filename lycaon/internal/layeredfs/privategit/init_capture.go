package privategit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// Only a new copy may start from an unfinished repository. A mount or
// evidence for removal requires a complete read, regardless of its config.
type metadataRequirement uint8

const (
	requireComplete metadataRequirement = iota
	allowIncomplete
)

// metadataCopies is how many small files are copied at once.
const metadataCopies = 16

func tryCaptureSourceMetadataOnce(ctx context.Context, layout sourceRepoLayout, stageGitDir string, config WorktreeKind, requirement metadataRequirement, attempt int, hook func(worktreeDir string, attempt int)) (bool, error) {
	before, hasLock, err := copyAndDigestCapturedMetadataToStage(layout, stageGitDir, config, requirement)
	reject := func(err error) (bool, error) {
		_ = os.RemoveAll(stageGitDir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err != nil || hasLock {
		return reject(err)
	}
	if hook != nil {
		hook(layout.worktreeDir, attempt)
	}
	after, hasLockAfter, err := snapshotMetadataDigests(ctx, layout, requirement)
	if err != nil || hasLockAfter || len(before) != len(after) {
		return reject(err)
	}
	for k, v := range before {
		if after[k] != v {
			return reject(nil)
		}
	}
	return true, nil
}

func openLayoutRoots(layout sourceRepoLayout) (gitRoot, commonRoot *os.Root, closeFn func(), err error) {
	gitRoot, err = os.OpenRoot(layout.gitDir)
	if err != nil {
		return nil, nil, nil, err
	}
	if layout.commonDir == layout.gitDir {
		return gitRoot, gitRoot, func() { _ = gitRoot.Close() }, nil
	}
	commonRoot, err = os.OpenRoot(layout.commonDir)
	if err != nil {
		_ = gitRoot.Close()
		return nil, nil, nil, err
	}
	return gitRoot, commonRoot, func() {
		_ = commonRoot.Close()
		_ = gitRoot.Close()
	}, nil
}

func readDirEntryNamesFromRoot(root *os.Root, requirement metadataRequirement) (map[string]bool, bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, false, err
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := e.Name()
		names[name] = true
		if requirement == allowIncomplete {
			continue
		}
		switch name {
		case "HEAD.lock", "index.lock", "config.lock", "packed-refs.lock":
			return nil, true, nil
		}
	}
	return names, false, nil
}

func walkRootTree(root *os.Root, relDir string, fn func(rel string, d fs.DirEntry) error) error {
	return walkRootTreeMode(root, relDir, false, false, fn)
}

func (requirement metadataRequirement) walk(root *os.Root, relDir string, fn func(rel string, d fs.DirEntry) error) error {
	return walkRootTreeMode(root, relDir, requirement == allowIncomplete, false, fn)
}

func walkRootTreeMode(root *os.Root, relDir string, skipGoneSubdirs, isSubdir bool, fn func(rel string, d fs.DirEntry) error) error {
	dir, err := openFolderIn(root, relDir)
	if err != nil {
		if skipGoneSubdirs && isSubdir && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return metadataReadError(relDir, err)
	}
	entries, readErr := fs.ReadDir(dir.FS(), ".")
	_ = dir.Close()
	if readErr != nil {
		if skipGoneSubdirs && isSubdir && errors.Is(readErr, fs.ErrNotExist) {
			return nil
		}
		return metadataReadError(relDir, readErr)
	}
	for _, d := range entries {
		childRel := filepath.Join(relDir, d.Name())
		if d.Type()&fs.ModeSymlink != 0 {
			return &fs.PathError{Op: "walk", Path: childRel, Err: ErrUnauthorizedGitTarget}
		}
		if err := fn(childRel, d); err != nil {
			if errors.Is(err, fs.SkipAll) {
				return fs.SkipAll
			}
			if errors.Is(err, fs.SkipDir) {
				continue
			}
			return err
		}
		if d.IsDir() {
			if err := walkRootTreeMode(root, childRel, skipGoneSubdirs, true, fn); err != nil {
				if errors.Is(err, fs.SkipAll) {
					return fs.SkipAll
				}
				return err
			}
		}
	}
	return nil
}

func snapshotMetadataDigests(ctx context.Context, layout sourceRepoLayout, requirement metadataRequirement) (map[string]string, bool, error) {
	gitRoot, commonRoot, closeRoots, err := openLayoutRoots(layout)
	if err != nil {
		return nil, false, err
	}
	defer closeRoots()

	gitNames, hasLock, err := readDirEntryNamesFromRoot(gitRoot, requirement)
	if err != nil || hasLock {
		return nil, hasLock, err
	}
	commonNames := gitNames
	if layout.commonDir != layout.gitDir {
		commonNames, hasLock, err = readDirEntryNamesFromRoot(commonRoot, requirement)
		if err != nil || hasLock {
			return nil, hasLock, err
		}
	}
	if obs, ok := ctx.(indexCaptureObserver); ok && gitNames["index"] {
		if opening := obs.indexCaptureHooks().opening; opening != nil {
			if err := opening(); err != nil {
				return nil, false, err
			}
		}
	}
	digests := make(map[string]string, 8)
	files := []struct {
		key      string
		root     *os.Root
		name     string
		maxBytes int64
		present  bool
	}{
		{"HEAD", gitRoot, "HEAD", gitrepo.MaxRefBytes, gitNames["HEAD"]},
		{"index", gitRoot, "index", maxGitIndexBytes, gitNames["index"]},
		{"config", commonRoot, "config", gitrepo.MaxConfigBytes, commonNames["config"]},
		{"packed-refs", commonRoot, "packed-refs", maxGitMetadataBytes, commonNames["packed-refs"]},
	}
	var mu sync.Mutex
	var firstErr error
	setErr := func(e error) {
		if e == nil {
			return
		}
		mu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		mu.Unlock()
	}
	setDigest := func(k, v string) {
		mu.Lock()
		digests[k] = v
		mu.Unlock()
	}
	for _, f := range files {
		if !f.present {
			digests[f.key] = "absent"
		}
	}
	var wg sync.WaitGroup
	for _, f := range files {
		if !f.present {
			continue
		}
		wg.Add(1)
		go func(key string, root *os.Root, name string, maxBytes int64) {
			defer wg.Done()
			raw, _, hErr := readBoundedRegularFromRoot(root, name, maxBytes)
			if hErr != nil {
				if requirement == allowIncomplete && os.IsNotExist(hErr) {
					setDigest(key, "absent")
					return
				}
				setErr(hErr)
				return
			}
			setDigest(key, sha256HexBytes(raw))
		}(f.key, f.root, f.name, f.maxBytes)
	}
	if commonNames["refs"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			walkErr := requirement.walk(commonRoot, "refs", func(rel string, d fs.DirEntry) error {
				if d.IsDir() {
					return nil
				}
				if strings.HasSuffix(d.Name(), ".lock") {
					if requirement == allowIncomplete {
						return nil
					}
					mu.Lock()
					hasLock = true
					mu.Unlock()
					return fs.SkipAll
				}
				raw, _, hErr := readBoundedRegularFromRoot(commonRoot, rel, gitrepo.MaxRefBytes)
				if hErr != nil {
					if os.IsNotExist(hErr) {
						mu.Lock()
						hasLock = true
						mu.Unlock()
						return fs.SkipAll
					}
					return hErr
				}
				mu.Lock()
				digests[filepath.ToSlash(rel)] = sha256HexBytes(raw)
				mu.Unlock()
				return nil
			})
			if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
				setErr(walkErr)
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, false, firstErr
	}
	if requirement == requireComplete && !hasLock {
		if err := digestStash(commonRoot, digests); err != nil {
			return nil, false, err
		}
	}
	return digests, hasLock, nil
}

func sha256HexBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func copyAndDigestCapturedMetadataToStage(layout sourceRepoLayout, stageGitDir string, config WorktreeKind, requirement metadataRequirement) (map[string]string, bool, error) {
	gitRoot, commonRoot, closeRoots, err := openLayoutRoots(layout)
	if err != nil {
		return nil, false, err
	}
	defer closeRoots()

	stageRoot, err := os.OpenRoot(stageGitDir)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = stageRoot.Close() }()

	capture, locked, err := stageMetadata(gitRoot, commonRoot, stageRoot, config, requirement, indexCaptureHooks{})
	if err == nil && !locked && requirement == requireComplete {
		err = digestStash(stageRoot, capture.digests)
	}
	return capture.digests, locked, err
}

// Unlike other reflogs, older stash entries contribute to the saved state.
func digestStash(root *os.Root, digests map[string]string) error {
	raw, _, err := readBoundedRegularFromRoot(root, filepath.Join("logs", "refs", "stash"), maxGitMetadataBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	digests["logs/refs/stash"] = sha256HexBytes(raw)
	return nil
}

func copyOptionalStageFileFromRoot(srcRoot, dstRoot *os.Root, rel string, maxBytes int64) error {
	raw, _, err := readBoundedRegularFromRoot(srcRoot, rel, maxBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return metadataReadError(rel, err)
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := dstRoot.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return dstRoot.WriteFile(rel, raw, 0o644)
}

func copyMetadataTree(srcDir, dstDir string) error {
	linfo, err := os.Lstat(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return ErrUnauthorizedGitTarget
	}
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return copyMetadataTreeFromRoot(srcRoot, ".", dstRoot, requireComplete)
}

func copyMetadataTreeFromRoot(srcRoot *os.Root, relDir string, dstRoot *os.Root, requirement metadataRequirement) error {
	if _, err := srcRoot.Lstat(relDir); err != nil {
		if requirement == allowIncomplete && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return metadataReadError(relDir, err)
	}
	if relDir != "." {
		if err := dstRoot.MkdirAll(relDir, 0o755); err != nil {
			return err
		}
	}
	// A project has a reflog for each branch it ever had.
	var copies sync.WaitGroup
	free := make(chan struct{}, metadataCopies)
	errs := make(chan error, 1)
	walkErr := requirement.walk(srcRoot, relDir, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return dstRoot.MkdirAll(rel, 0o755)
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		free <- struct{}{}
		copies.Go(func() {
			defer func() { <-free }()
			if err := copyMetadataFile(srcRoot, dstRoot, rel, requirement); err != nil {
				select {
				case errs <- err:
				default:
				}
			}
		})
		return nil
	})
	copies.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return walkErr
	}
}

func copyMetadataFile(srcRoot, dstRoot *os.Root, rel string, requirement metadataRequirement) error {
	if requirement == allowIncomplete {
		return copyOptionalStageFileFromRoot(srcRoot, dstRoot, rel, maxGitMetadataBytes)
	}
	raw, _, err := readBoundedRegularFromRoot(srcRoot, rel, maxGitMetadataBytes)
	if err != nil {
		return err
	}
	return dstRoot.WriteFile(rel, raw, 0o644)
}

func setupPrivateLinkedWorktreeMetadata(privateGitDir, worktreeDir, wtName string) error {
	if !filepath.IsLocal(wtName) || strings.ContainsAny(wtName, `/\`) {
		return ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(privateGitDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	wtRel := filepath.Join("worktrees", wtName)
	if err := root.MkdirAll(wtRel, 0o755); err != nil {
		return err
	}
	headBytes, _, err := readBoundedRegularFromRoot(root, "HEAD", gitrepo.MaxRefBytes)
	if err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(wtRel, "HEAD"), headBytes, 0o644); err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(wtRel, "commondir"), []byte("../..\n"), 0o644); err != nil {
		return err
	}
	return root.WriteFile(filepath.Join(wtRel, "gitdir"), []byte(filepath.Join(worktreeDir, ".git")+"\n"), 0o644)
}

type lsFilesStageSink struct {
	rem  []byte
	seen map[string]struct{}
	oids []string
}

func (s *lsFilesStageSink) Write(p []byte) (int, error) {
	s.rem = append(s.rem, p...)
	for {
		nl := bytes.IndexByte(s.rem, '\n')
		if nl < 0 {
			break
		}
		s.parseLine(s.rem[:nl])
		s.rem = s.rem[nl+1:]
	}
	return len(p), nil
}

func (s *lsFilesStageSink) flush() {
	if len(s.rem) > 0 {
		s.parseLine(s.rem)
		s.rem = nil
	}
}

func (s *lsFilesStageSink) parseLine(line []byte) {
	fields := bytes.Fields(line)
	if len(fields) >= 2 && string(fields[0]) != "160000" && len(fields[1]) == 40 {
		oid := strings.ToLower(string(fields[1]))
		if isHexString(oid) {
			if _, ok := s.seen[oid]; !ok {
				s.seen[oid] = struct{}{}
				s.oids = append(s.oids, oid)
			}
		}
	}
}
