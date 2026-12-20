package repochange

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// IsPrivateCredentialEntry checks a single child of an admitted directory.
// A recovery-only .paintedwolf still needs a watch before enumeration so
// the first ordinary sibling cannot appear unnoticed. Only the recovery
// subtree and active holds are excluded from credential discovery.
func IsPrivateCredentialEntry(parent *os.Root, root, rel string) (bool, error) {
	return privateCredentialPath(parent, nil, root, rel)
}

// IsPrivateCredentialDirectory classifies an already verified scan target.
// A staging hold must match the same directory generation.
func IsPrivateCredentialDirectory(dir *os.Root, root, rel string) (bool, error) {
	if dir == nil {
		return false, os.ErrInvalid
	}
	return privateCredentialPath(nil, dir, root, rel)
}

func privateCredentialPath(parent, target *os.Root, root, rel string) (bool, error) {
	rel = filepath.Clean(rel)
	if !filepath.IsLocal(rel) {
		return false, os.ErrInvalid
	}
	path := filepath.Join(root, rel)
	if settingsoverlay.HasRecoverySegment(path) {
		return true, nil
	}
	privateTrees.RLock()
	haveHolds := len(privateTrees.paths) > 0
	privateTrees.RUnlock()
	if haveHolds {
		physical := fspath.CanonicalPath(root)
		if physical == "" {
			return false, os.ErrInvalid
		}
		privateTrees.RLock()
		held := heldPrivateTreeLocked(filepath.ToSlash(filepath.Join(physical, rel)))
		privateTrees.RUnlock()
		if held {
			return true, nil
		}
	}
	name := filepath.Base(path)
	return fseffect.IsStagingAt(name, func() (string, error) {
		dir, closeDir, err := credentialEntryParent(parent, root, rel)
		if err != nil {
			return "", err
		}
		defer closeDir()
		if target != nil {
			before, err := dir.Lstat(name)
			if err != nil {
				return "", err
			}
			open, err := target.Stat(".")
			if err != nil || !os.SameFile(before, open) {
				return "", os.ErrInvalid
			}
		}
		file, err := dir.Open(".")
		if err != nil {
			return "", err
		}
		defer func() { _ = file.Close() }()
		return fspath.FileIdentity(file)
	})
}

var errNotPrivateDirectory = errors.New("private check requires a directory")

func openPrivateCheckDir(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, errNotPrivateDirectory
	}
	child, err := parent.OpenRoot(fspath.DirectoryRootPath(name))
	if err != nil {
		return nil, err
	}
	after, err := child.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = child.Close()
		if err != nil {
			return nil, err
		}
		return nil, os.ErrInvalid
	}
	return child, nil
}

// A watcher notification carries a name without an open parent. Reconstruct
// the parent one component at a time only when metadata is actually needed.
func credentialEntryParent(parent *os.Root, root, rel string) (*os.Root, func(), error) {
	if parent != nil {
		return parent, func() {}, nil
	}
	if rel == "." {
		root, rel = filepath.Dir(root), filepath.Base(root)
	}
	before, err := os.Lstat(root)
	if err != nil {
		return nil, nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errNotPrivateDirectory
	}
	cur, err := os.OpenRoot(fspath.DirectoryRootPath(root))
	if err != nil {
		return nil, nil, err
	}
	after, statErr := cur.Stat(".")
	if statErr != nil || !os.SameFile(before, after) {
		_ = cur.Close()
		return nil, nil, os.ErrInvalid
	}
	if dir := filepath.Dir(rel); dir != "." {
		for _, seg := range strings.Split(filepath.ToSlash(dir), "/") {
			next, openErr := openPrivateCheckDir(cur, seg)
			_ = cur.Close()
			if openErr != nil {
				return nil, nil, openErr
			}
			cur = next
		}
	}
	return cur, func() { _ = cur.Close() }, nil
}

func privateCredentialWatch(root, rel string) bool {
	// Uncertain metadata must still trigger credential reconciliation.
	private, err := IsPrivateCredentialEntry(nil, root, rel)
	return err == nil && private
}

// Only publication suppresses a recovery-only container. A metadata
// failure or a partial enumeration must still trigger reconciliation.
func privateWatcherNotice(root, rel string) bool {
	private, err := IsPrivateCredentialEntry(nil, root, rel)
	if err != nil || private {
		return err == nil && private
	}
	return recoveryOnlyNotice(root, rel)
}

func recoveryOnlyNotice(root, rel string) bool {
	if !filepath.IsLocal(rel) || filepath.Base(rel) != settingsoverlay.DirName() {
		return false
	}
	dir, closeDir, err := credentialEntryParent(nil, root, rel)
	if err != nil {
		return false
	}
	defer closeDir()
	overlay, err := openPrivateCheckDir(dir, settingsoverlay.DirName())
	if err != nil {
		return false
	}
	defer func() { _ = overlay.Close() }()
	file, err := overlay.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	names, err := file.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return len(names) == 1 && names[0] == settingsoverlay.RecoveryDirName
}
