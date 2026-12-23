package privategit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

func tryCaptureSourceMetadataOnce(layout sourceRepoLayout, stageGitDir string, attempt int, hook func(worktreeDir string, attempt int)) (bool, error) {
	before, hasLock, err := copyAndDigestCapturedMetadataToStage(layout, stageGitDir)
	if err != nil {
		_ = os.RemoveAll(stageGitDir)
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if hasLock {
		_ = os.RemoveAll(stageGitDir)
		return false, nil
	}
	if hook != nil {
		hook(layout.worktreeDir, attempt)
	}
	after, hasLockAfter, err := snapshotMetadataDigests(layout)
	if err != nil || hasLockAfter || len(before) != len(after) {
		_ = os.RemoveAll(stageGitDir)
		return false, err
	}
	for k, v := range before {
		if after[k] != v {
			_ = os.RemoveAll(stageGitDir)
			return false, nil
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

func readDirEntryNamesFromRoot(root *os.Root) (map[string]bool, bool, error) {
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
		switch name {
		case "HEAD.lock", "index.lock", "config.lock", "packed-refs.lock":
			return nil, true, nil
		}
	}
	return names, false, nil
}

func walkRootTree(root *os.Root, relDir string, fn func(rel string, d fs.DirEntry) error) error {
	info, err := root.Lstat(relDir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ErrUnauthorizedGitTarget
	}
	dir, err := root.Open(relDir)
	if err != nil {
		return err
	}
	openedInfo, err := dir.Stat()
	if err != nil {
		_ = dir.Close()
		return err
	}
	if !openedInfo.IsDir() || !os.SameFile(info, openedInfo) {
		_ = dir.Close()
		return ErrUnauthorizedGitTarget
	}
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil {
		return readErr
	}
	for _, d := range entries {
		if d.Type()&fs.ModeSymlink != 0 {
			return ErrUnauthorizedGitTarget
		}
		childRel := filepath.Join(relDir, d.Name())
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
			if err := walkRootTree(root, childRel, fn); err != nil {
				if errors.Is(err, fs.SkipAll) {
					return fs.SkipAll
				}
				return err
			}
		}
	}
	return nil
}

func snapshotMetadataDigests(layout sourceRepoLayout) (map[string]string, bool, error) {
	gitRoot, commonRoot, closeRoots, err := openLayoutRoots(layout)
	if err != nil {
		return nil, false, err
	}
	defer closeRoots()

	gitNames, hasLock, err := readDirEntryNamesFromRoot(gitRoot)
	if err != nil || hasLock {
		return nil, hasLock, err
	}
	commonNames := gitNames
	if layout.commonDir != layout.gitDir {
		commonNames, hasLock, err = readDirEntryNamesFromRoot(commonRoot)
		if err != nil || hasLock {
			return nil, hasLock, err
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
		{"HEAD", gitRoot, "HEAD", maxGitPointerBytes, gitNames["HEAD"]},
		{"index", gitRoot, "index", maxGitIndexBytes, gitNames["index"]},
		{"config", commonRoot, "config", maxGitMetadataBytes, commonNames["config"]},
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
				if os.IsNotExist(hErr) {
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
			walkErr := walkRootTree(commonRoot, "refs", func(rel string, d fs.DirEntry) error {
				if d.IsDir() {
					return nil
				}
				if strings.HasSuffix(d.Name(), ".lock") {
					mu.Lock()
					hasLock = true
					mu.Unlock()
					return fs.SkipAll
				}
				raw, _, hErr := readBoundedRegularFromRoot(commonRoot, rel, maxGitPointerBytes)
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
			if walkErr != nil && !os.IsNotExist(walkErr) && !errors.Is(walkErr, fs.SkipAll) {
				setErr(walkErr)
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, false, firstErr
	}
	return digests, hasLock, nil
}

func sha256HexBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func copyAndDigestCapturedMetadataToStage(layout sourceRepoLayout, stageGitDir string) (map[string]string, bool, error) {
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

	gitNames, hasLock, err := readDirEntryNamesFromRoot(gitRoot)
	if err != nil || hasLock {
		return nil, hasLock, err
	}
	commonNames := gitNames
	if layout.commonDir != layout.gitDir {
		commonNames, hasLock, err = readDirEntryNamesFromRoot(commonRoot)
		if err != nil || hasLock {
			return nil, hasLock, err
		}
	}
	for _, sub := range gitrepo.PrivateMetadataDirs() {
		if err := stageRoot.MkdirAll(sub, 0o755); err != nil {
			return nil, false, err
		}
	}
	digests := make(map[string]string, 8)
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
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		headBytes, _, hErr := readBoundedRegularFromRoot(gitRoot, "HEAD", maxGitPointerBytes)
		if hErr != nil {
			setErr(hErr)
			return
		}
		setDigest("HEAD", sha256HexBytes(headBytes))
		setErr(stageRoot.WriteFile("HEAD", headBytes, 0o644))
	}()
	go func() {
		defer wg.Done()
		digest, iErr := stageCapturedIndex(gitRoot, stageRoot, layout.gitDir, gitNames["index"])
		if iErr != nil {
			setErr(iErr)
			return
		}
		setDigest("index", digest)
	}()
	go func() {
		defer wg.Done()
		var cfgBytes []byte
		if commonNames["config"] {
			var cErr error
			cfgBytes, _, cErr = readBoundedRegularFromRoot(commonRoot, "config", maxGitMetadataBytes)
			if cErr != nil {
				setErr(cErr)
				return
			}
			setDigest("config", sha256HexBytes(cfgBytes))
		} else {
			setDigest("config", "absent")
		}
		sanitized, sErr := SanitizeGitConfig(cfgBytes)
		if sErr != nil {
			setErr(sErr)
			return
		}
		setErr(stageRoot.WriteFile("config", sanitized, 0o644))
	}()
	go func() {
		defer wg.Done()
		if !commonNames["packed-refs"] {
			setDigest("packed-refs", "absent")
			return
		}
		prBytes, _, pErr := readBoundedRegularFromRoot(commonRoot, "packed-refs", maxGitMetadataBytes)
		if pErr != nil {
			setErr(pErr)
			return
		}
		setDigest("packed-refs", sha256HexBytes(prBytes))
		setErr(stageRoot.WriteFile("packed-refs", prBytes, 0o644))
	}()
	if commonNames["refs"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			walkErr := walkRootTree(commonRoot, "refs", func(rel string, d fs.DirEntry) error {
				if d.IsDir() {
					return stageRoot.MkdirAll(rel, 0o755)
				}
				if strings.HasSuffix(d.Name(), ".lock") {
					mu.Lock()
					hasLock = true
					mu.Unlock()
					return fs.SkipAll
				}
				raw, _, readErr := readBoundedRegularFromRoot(commonRoot, rel, maxGitPointerBytes)
				if readErr != nil {
					return readErr
				}
				setDigest(filepath.ToSlash(rel), sha256HexBytes(raw))
				return stageRoot.WriteFile(rel, raw, 0o644)
			})
			if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
				setErr(walkErr)
			}
		}()
	}
	if commonNames["logs"] || (layout.gitDir != layout.commonDir && gitNames["logs"]) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if commonNames["logs"] {
				if lErr := copyMetadataTreeFromRoot(commonRoot, "logs", stageRoot); lErr != nil {
					setErr(lErr)
					return
				}
			}
			if layout.gitDir != layout.commonDir && gitNames["logs"] {
				setErr(copyOptionalStageFileFromRoot(gitRoot, stageRoot, filepath.Join("logs", "HEAD"), maxGitMetadataBytes))
			}
		}()
	}
	if commonNames["info"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			setErr(copyOptionalStageFileFromRoot(commonRoot, stageRoot, filepath.Join("info", "exclude"), maxGitMetadataBytes))
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, false, firstErr
	}
	return digests, hasLock, nil
}

func stageCapturedIndex(gitRoot, stageRoot *os.Root, gitDir string, present bool) (string, error) {
	if !present {
		return "absent", nil
	}
	idxBytes, idxInfo, err := readBoundedRegularFromRoot(gitRoot, "index", maxGitIndexBytes)
	if err != nil {
		return "", err
	}
	shared, err := SharedIndexNames(gitDir)
	if err != nil {
		return "", err
	}
	for _, name := range shared {
		if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
			return "", ErrUnauthorizedGitTarget
		}
		if err := copyOptionalStageFileFromRoot(gitRoot, stageRoot, name, maxGitIndexBytes); err != nil {
			return "", err
		}
	}
	if err := stageRoot.WriteFile("index", idxBytes, 0o644); err != nil {
		return "", err
	}
	// Keep the source index timestamp so Git re-hashes same-second same-size edits under checkStat=minimal.
	if err := stageRoot.Chtimes("index", idxInfo.ModTime(), idxInfo.ModTime()); err != nil {
		return "", err
	}
	return sha256HexBytes(idxBytes), nil
}

func copyOptionalStageFileFromRoot(srcRoot, dstRoot *os.Root, rel string, maxBytes int64) error {
	raw, _, err := readBoundedRegularFromRoot(srcRoot, rel, maxBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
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
	return copyMetadataTreeFromRoot(srcRoot, ".", dstRoot)
}

func copyMetadataTreeFromRoot(srcRoot *os.Root, relDir string, dstRoot *os.Root) error {
	if _, err := srcRoot.Lstat(relDir); os.IsNotExist(err) {
		return nil
	}
	if relDir != "." {
		if err := dstRoot.MkdirAll(relDir, 0o755); err != nil {
			return err
		}
	}
	return walkRootTree(srcRoot, relDir, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return dstRoot.MkdirAll(rel, 0o755)
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		raw, _, readErr := readBoundedRegularFromRoot(srcRoot, rel, maxGitMetadataBytes)
		if readErr != nil {
			return readErr
		}
		return dstRoot.WriteFile(rel, raw, 0o644)
	})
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
	headBytes, _, err := readBoundedRegularFromRoot(root, "HEAD", maxGitPointerBytes)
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

// collectCapturedRefAndIndexOIDs lists the objects a private repository's refs,
// HEAD and index name, its refs, and a digest of what the index stages. The
// digest leaves out the index's cached file times, which a read-only Git
// command may rewrite.
func collectCapturedRefAndIndexOIDs(ctx context.Context, stageGitDir string) (oids []string, refs map[string]string, indexDigest string, err error) {
	refs = make(map[string]string)
	if packed, err := os.ReadFile(filepath.Join(stageGitDir, "packed-refs")); err == nil {
		for _, line := range strings.Split(string(packed), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && len(fields[0]) == 40 && isHexString(fields[0]) {
				refs[fields[1]] = strings.ToLower(fields[0])
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, "", err
	}
	refsRoot := filepath.Join(stageGitDir, "refs")
	walkErr := filepath.WalkDir(refsRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		rel, rErr := filepath.Rel(stageGitDir, path)
		if rErr != nil {
			return rErr
		}
		refName := filepath.ToSlash(rel)
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			if os.IsNotExist(rErr) {
				return nil
			}
			return rErr
		}
		val := strings.TrimSpace(string(raw))
		if len(val) == 40 && isHexString(val) {
			refs[refName] = strings.ToLower(val)
			return nil
		}
		if strings.HasPrefix(val, "ref:") {
			return nil
		}
		return fmt.Errorf("%w: invalid ref %s", ErrCorruptObjectStore, refName)
	})
	if walkErr != nil && !os.IsNotExist(walkErr) {
		return nil, nil, "", walkErr
	}
	for _, oid := range refs {
		oids = append(oids, oid)
	}
	headRaw, err := os.ReadFile(filepath.Join(stageGitDir, "HEAD"))
	if err != nil {
		return nil, nil, "", err
	}
	headStr := strings.TrimSpace(string(headRaw))
	if strings.HasPrefix(headStr, "ref:") {
		targetRef := strings.TrimSpace(strings.TrimPrefix(headStr, "ref:"))
		if oid, ok := refs[targetRef]; ok {
			oids = append(oids, oid)
		}
	} else if len(headStr) == 40 && isHexString(headStr) {
		oids = append(oids, strings.ToLower(headStr))
	} else {
		return nil, nil, "", fmt.Errorf("%w: invalid HEAD %q", ErrCorruptObjectStore, headStr)
	}
	idxPath := filepath.Join(stageGitDir, "index")
	if _, err := os.Stat(idxPath); err == nil {
		sink := &lsFilesStageSink{seen: make(map[string]struct{}), entries: sha256.New()}
		out, code, gErr := gitexec.RunTo(ctx, filepath.Dir(stageGitDir), []string{"--git-dir=" + stageGitDir, "ls-files", "--stage"}, gitexec.Opts{
			Profile:   gitexec.ProfileHermetic,
			IndexFile: idxPath,
		}, sink)
		sink.flush()
		if gErr != nil || code != 0 {
			return nil, nil, "", fmt.Errorf("%w: invalid git index (exit %d): %w: %s", ErrCorruptObjectStore, code, gErr, strings.TrimSpace(string(out)))
		}
		if sink.count > 0 {
			indexDigest = hex.EncodeToString(sink.entries.Sum(nil))
		}
		seen := make(map[string]struct{}, len(oids)+len(sink.oids))
		for _, oid := range oids {
			seen[oid] = struct{}{}
		}
		for _, oid := range sink.oids {
			if _, exists := seen[oid]; !exists {
				seen[oid] = struct{}{}
				oids = append(oids, oid)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, "", fmt.Errorf("%w: stat git index %s: %w", ErrCorruptObjectStore, idxPath, err)
	}
	sort.Strings(oids)
	return oids, refs, indexDigest, nil
}

type lsFilesStageSink struct {
	rem  []byte
	seen map[string]struct{}
	oids []string
	// entries digests every listed entry, and count is how many there were.
	entries hash.Hash
	count   int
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
	_, _ = s.entries.Write(line)
	_, _ = s.entries.Write([]byte{'\n'})
	s.count++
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
