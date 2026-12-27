package privategit

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitrepo"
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
	wg.Add(4)
	go func() {
		defer wg.Done()
		if !gitNames["HEAD"] && requirement == allowIncomplete {
			head = "ref: refs/heads/main"
			setDigest("HEAD", "absent")
			setErr(stageRoot.WriteFile("HEAD", []byte(head+"\n"), 0o644))
			return
		}
		headBytes, _, hErr := readBoundedRegularFromRoot(gitRoot, "HEAD", gitrepo.MaxRefBytes)
		if hErr != nil {
			setErr(metadataReadError("HEAD", hErr))
			return
		}
		head = strings.TrimSpace(string(headBytes))
		setDigest("HEAD", sha256HexBytes(headBytes))
		setErr(stageRoot.WriteFile("HEAD", headBytes, 0o644))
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
	go func() {
		defer wg.Done()
		locked, rErr := stageRefsAndPackedRefs(commonRoot, stageRoot, commonNames, requirement, hooks, setDigest)
		if locked {
			mu.Lock()
			hasLock = true
			mu.Unlock()
		}
		setErr(rErr)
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
	if listed["refs"] {
		walkErr := requirement.walk(commonRoot, "refs", func(rel string, d fs.DirEntry) error {
			if d.IsDir() {
				if err := stageRoot.MkdirAll(rel, 0o755); err != nil {
					return err
				}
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
			raw, _, readErr := readBoundedRegularFromRoot(commonRoot, rel, gitrepo.MaxRefBytes)
			if readErr != nil {
				if requirement == allowIncomplete && errors.Is(readErr, fs.ErrNotExist) {
					return nil
				}
				return metadataReadError(rel, readErr)
			}
			setDigest(filepath.ToSlash(rel), sha256HexBytes(raw))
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
			return hasLock, nil
		}
		return hasLock, metadataReadError("packed-refs", pErr)
	}
	setDigest("packed-refs", sha256HexBytes(prBytes))
	return hasLock, stageRoot.WriteFile("packed-refs", prBytes, 0o644)
}

func metadataReadError(name string, err error) error {
	var path *fs.PathError
	if errors.As(err, &path) && path.Path == name {
		return err
	}
	return &fs.PathError{Op: "read", Path: name, Err: err}
}
