package privategit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// Older workspaces relaxed Git's index checks. Match the complete host block at a
// parsed section boundary so that worker values and continuations survive verbatim.
func restoreIndexChecks(raw []byte) ([]byte, error) {
	const core = "[core]\n\tbare = false\n\tlogallrefupdates = true\n"
	const relaxed = "\tcheckStat = minimal\n\ttrustctime = false\n"
	const prior = core + relaxed + "[gc]\n\tauto = 0\n"
	if !bytes.Contains(raw, []byte(prior)) {
		return nil, nil
	}
	sanitized, err := SanitizeGitConfig([]byte("[core]\n" + relaxed))
	if err != nil || string(sanitized) != privateGitBaseConfig {
		return nil, err
	}
	entries, err := parseGitConfig(raw)
	if err != nil {
		return nil, err
	}
	var out []byte
	start := 0
	for _, entry := range entries {
		i := entry.headerOffset
		if i < start || !bytes.HasPrefix(raw[i:], []byte(prior)) {
			continue
		}
		if i != 0 && raw[i-1] != '\n' && string(raw[:i]) != "\uFEFF" {
			continue
		}
		out = append(out, raw[start:i+len(core)]...)
		start = i + len(core) + len(relaxed)
	}
	if start == 0 {
		return nil, nil
	}
	return append(out, raw[start:]...), nil
}

func reopenPrivateConfig(m *Manager, view *managedView, repoRel, gitDir string) error {
	if !filepath.IsLocal(repoRel) || !isAllowedPrivateGitLocation(m, view, view.viewID, repoRel, gitDir) {
		return fmt.Errorf("%w: %w", layeredfs.ErrGitPending, ErrUnauthorizedGitTarget)
	}
	for _, base := range []string{m.cfg.BackingDir, m.canonBackingDir, view.worktreeDir, view.canonWorktreeDir} {
		rel, err := filepath.Rel(base, gitDir)
		if base == "" || err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if err := repairPrivateConfig(base, rel); err != nil {
			return fmt.Errorf("%w: reopen private Git config: %w", layeredfs.ErrGitPending, err)
		}
		return nil
	}
	return fmt.Errorf("%w: %w", layeredfs.ErrGitPending, ErrUnauthorizedGitTarget)
}

func repairPrivateConfig(base, rel string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	path := filepath.Join(rel, "config")
	if err := confineRootPath(root, path, ErrUnauthorizedGitTarget); err != nil {
		return err
	}
	dir, err := root.OpenRoot(rel)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	raw, info, err := readBoundedRegularFromRoot(dir, "config", maxGitMetadataBytes)
	if err != nil {
		return err
	}
	next, err := restoreIndexChecks(raw)
	if err != nil || next == nil {
		return err
	}
	return replacePrivateConfig(dir, fseffect.Location{Root: base, Rel: path}, info, raw, next)
}

// Hold Git's writer lock and recheck the observed file under the replacement lock.
func replacePrivateConfig(dir *os.Root, loc fseffect.Location, info os.FileInfo, raw, next []byte) (err error) {
	parent, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	identity, err := fspath.FileIdentity(parent)
	if err != nil {
		return err
	}
	lock, err := dir.OpenFile("config.lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		held, statErr := lock.Stat()
		current, lookupErr := dir.Lstat("config.lock")
		err = errors.Join(err, statErr, lookupErr, lock.Close())
		if statErr == nil && lookupErr == nil && os.SameFile(held, current) {
			err = errors.Join(err, dir.Remove("config.lock"))
		}
	}()
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: loc, ExpectedParentIdentity: identity, PreserveMode: true,
		Source: bytes.NewReader(next),
		BeforeCommit: func(target fseffect.Target, _ fseffect.Result) error {
			file, err := target.Open()
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			current, err := file.Stat()
			if err != nil {
				return err
			}
			if !os.SameFile(info, current) {
				return ErrUnauthorizedGitTarget
			}
			data, err := io.ReadAll(io.LimitReader(file, int64(len(raw))+1))
			if err != nil {
				return err
			}
			if !bytes.Equal(data, raw) {
				return ErrUnauthorizedGitTarget
			}
			return nil
		},
	})
	return err
}
