package privategit

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

type capturedMetadata struct {
	head    string
	digests map[string]string
}

type indexCaptureObserver interface {
	indexCaptureHooks() indexCaptureHooks
}

// StageCopiedMetadata reads only from the roots surveyed for this copy.
// For an ordinary checkout gitRoot and commonRoot are the same handle.
func StageCopiedMetadata(ctx context.Context, gitRoot, commonRoot, stageRoot *os.Root) (string, error) {
	var hooks indexCaptureHooks
	if obs, ok := ctx.(indexCaptureObserver); ok {
		hooks = obs.indexCaptureHooks()
	}
	capture, _, err := stageMetadata(gitRoot, commonRoot, stageRoot, CopiedWorktree, allowIncomplete, hooks)
	if err != nil {
		return "", err
	}
	return capture.head, nil
}

func stageMetadata(gitRoot, commonRoot, stageRoot *os.Root, config WorktreeKind, requirement metadataRequirement, hooks indexCaptureHooks) (capturedMetadata, bool, error) {
	gitNames, hasLock, err := readDirEntryNamesFromRoot(gitRoot, requirement)
	if err != nil || hasLock {
		return capturedMetadata{}, hasLock, err
	}
	commonNames := gitNames
	if commonRoot != gitRoot {
		commonNames, hasLock, err = readDirEntryNamesFromRoot(commonRoot, requirement)
		if err != nil || hasLock {
			return capturedMetadata{}, hasLock, err
		}
	}
	for _, sub := range gitrepo.PrivateMetadataDirs() {
		if err := stageRoot.MkdirAll(sub, 0o755); err != nil {
			return capturedMetadata{}, false, err
		}
	}
	var head string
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
	wg.Add(3)
	go func() {
		defer wg.Done()
		var captureErr error
		head, hasLock, captureErr = stageHeadAndRefs(gitRoot, commonRoot, stageRoot, gitNames["HEAD"], commonNames, requirement, hooks, setDigest)
		setErr(captureErr)
	}()
	go func() {
		defer wg.Done()
		digest, iErr := stageCapturedIndex(gitRoot, stageRoot, gitNames["index"], requirement, hooks)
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
			cfgBytes, _, cErr = readBoundedRegularFromRoot(commonRoot, "config", gitrepo.MaxConfigBytes)
			if cErr != nil {
				setErr(metadataReadError("config", cErr))
				return
			}
			setDigest("config", sha256HexBytes(cfgBytes))
		} else {
			setDigest("config", "absent")
		}
		sanitized, sErr := SanitizeGitConfig(cfgBytes, config)
		if sErr != nil {
			setErr(&fs.PathError{Op: "sanitize", Path: "config", Err: sErr})
			return
		}
		setErr(stageRoot.WriteFile("config", sanitized, 0o644))
	}()
	if commonNames["logs"] || (commonRoot != gitRoot && gitNames["logs"]) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if commonNames["logs"] {
				if lErr := copyMetadataTreeFromRoot(commonRoot, "logs", stageRoot, requirement); lErr != nil {
					setErr(lErr)
					return
				}
			}
			if commonRoot != gitRoot && gitNames["logs"] {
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
		return capturedMetadata{}, false, firstErr
	}
	return capturedMetadata{head: head, digests: digests}, hasLock, nil
}

// HEAD precedes the loose and packed refs. A switch can leave us on
// the earlier branch. Only a missing tip needs a second look at HEAD.
func stageHeadAndRefs(gitRoot, commonRoot, stageRoot *os.Root, hasHead bool, listed map[string]bool, requirement metadataRequirement, hooks indexCaptureHooks, setDigest func(string, string)) (string, bool, error) {
	synthetic := !hasHead && requirement == allowIncomplete
	raw := []byte("ref: refs/heads/main\n")
	if !synthetic {
		var err error
		raw, _, err = readBoundedRegularFromRoot(gitRoot, "HEAD", gitrepo.MaxRefBytes)
		if err != nil {
			return "", false, metadataReadError("HEAD", err)
		}
	}
	for attempt := 0; attempt < defaultCaptureAttempts; attempt++ {
		head := strings.TrimSpace(string(raw))
		if synthetic {
			setDigest("HEAD", "absent")
		} else {
			setDigest("HEAD", sha256HexBytes(raw))
		}
		if err := stageRoot.WriteFile("HEAD", raw, 0644); err != nil {
			return "", false, err
		}
		locked, err := stageRefsAndPackedRefs(commonRoot, stageRoot, listed, requirement, hooks, setDigest)
		if err != nil || locked || requirement != allowIncomplete || synthetic {
			return head, locked, err
		}
		staged, err := (&openedRepo{root: stageRoot}).head()
		if err != nil || staged.oid != "" {
			return head, false, err
		}
		next, _, err := readBoundedRegularFromRoot(gitRoot, "HEAD", gitrepo.MaxRefBytes)
		if err != nil {
			return "", false, metadataReadError("HEAD", err)
		}
		if strings.TrimSpace(string(next)) == head {
			return head, false, nil
		}
		if err := stageRoot.RemoveAll("refs"); err != nil {
			return "", false, err
		}
		if err := stageRoot.Remove("packed-refs"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
		for _, dir := range gitrepo.PrivateMetadataDirs() {
			if dir == "refs" || strings.HasPrefix(filepath.ToSlash(dir), "refs/") {
				if err := stageRoot.MkdirAll(dir, 0755); err != nil {
					return "", false, err
				}
			}
		}
		raw = next
	}
	return "", false, layeredfs.ErrGitPending
}

func stageRefsAndPackedRefs(
	commonRoot, stageRoot *os.Root,
	listed map[string]bool,
	requirement metadataRequirement,
	hooks indexCaptureHooks,
	setDigest func(k, v string),
) (bool, error) {
	// Read loose refs before packed-refs so any ref packed and unlinked
	// during the loose walk is still captured from packed-refs below.
	hasLock := false
	loose := map[string]string{}
	if listed["refs"] {
		walkErr := requirement.walk(commonRoot, "refs", func(folder *os.Root, rel string, d fs.DirEntry) error {
			if d.IsDir() {
				if hooks.refDirOpening != nil {
					return hooks.refDirOpening(rel)
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".lock") {
				if requirement == allowIncomplete {
					return nil
				}
				hasLock = true
				return fs.SkipAll
			}
			if hooks.refOpening != nil {
				if hErr := hooks.refOpening(); hErr != nil {
					return hErr
				}
			}
			raw, _, readErr := readBoundedRegularFromRoot(folder, d.Name(), gitrepo.MaxRefBytes)
			if readErr != nil {
				if requirement == allowIncomplete && errors.Is(readErr, fs.ErrNotExist) {
					return nil
				}
				return metadataReadError(rel, readErr)
			}
			name := filepath.ToSlash(rel)
			setDigest(name, sha256HexBytes(raw))
			if oid := strings.TrimSpace(string(raw)); len(oid) == 40 && isHexString(oid) && canBePacked(name) {
				loose[name] = strings.ToLower(oid)
				return nil
			}
			if err := stageRoot.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
				return err
			}
			return stageRoot.WriteFile(rel, raw, 0o644)
		})
		if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
			return hasLock, walkErr
		}
	}
	if hooks.refsRead != nil {
		if hErr := hooks.refsRead(); hErr != nil {
			return hasLock, hErr
		}
	}
	prBytes, _, pErr := readBoundedRegularFromRoot(commonRoot, "packed-refs", maxGitMetadataBytes)
	if pErr != nil {
		if (requirement == allowIncomplete || !listed["packed-refs"]) && errors.Is(pErr, fs.ErrNotExist) {
			setDigest("packed-refs", "absent")
			return hasLock, stagePackedRefs(stageRoot, nil, loose)
		}
		return hasLock, metadataReadError("packed-refs", pErr)
	}
	setDigest("packed-refs", sha256HexBytes(prBytes))
	return hasLock, stagePackedRefs(stageRoot, prBytes, loose)
}

// canBePacked reports a ref that Git itself keeps in packed-refs. The refs of one worktree stay files.
func canBePacked(ref string) bool {
	for _, own := range []string{"refs/bisect/", "refs/worktree/", "refs/rewritten/"} {
		if strings.HasPrefix(ref, own) {
			return false
		}
	}
	return isValidGitRefName(ref) && !strings.ContainsFunc(ref, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[", r)
	})
}

// stagePackedRefs writes the loose refs into packed-refs, where they win over the packed ones as they do in
// Git. A project can have tens of thousands, and every command would open each file through the mount.
func stagePackedRefs(stageRoot *os.Root, packed []byte, loose map[string]string) error {
	if len(loose) == 0 {
		if packed == nil {
			return nil
		}
		return stageRoot.WriteFile("packed-refs", packed, 0o644)
	}
	entries := make(map[string]string, len(loose))
	last := ""
	for line := range strings.Lines(string(packed)) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "^") {
			// What the tag above leads to.
			if last != "" {
				entries[last] += line + "\n"
			}
			continue
		}
		oid, name, found := strings.Cut(line, " ")
		if last = ""; !found || len(oid) != 40 || !isHexString(oid) {
			continue
		}
		if _, replaced := loose[name]; !replaced {
			last = name
			entries[name] = line + "\n"
		}
	}
	for name, oid := range loose {
		entries[name] = oid + " " + name + "\n"
	}
	return stageRoot.WriteFile("packed-refs", packedRefsFile(entries), 0o644)
}

// packedRefsFile is the file for entries by ref name. Its header leaves it to Git to peel tags.
func packedRefsFile(entries map[string]string) []byte {
	var file strings.Builder
	file.WriteString("# pack-refs with: sorted \n")
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		file.WriteString(entries[name])
	}
	return []byte(file.String())
}

func metadataReadError(name string, err error) error {
	var path *fs.PathError
	if errors.As(err, &path) && path.Path == name {
		return err
	}
	return &fs.PathError{Op: "read", Path: name, Err: err}
}
