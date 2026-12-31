package sourcerewind

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func location(root, path string) (fseffect.Location, error) {
	rel := filepath.FromSlash(path)
	if root == "" || !filepath.IsAbs(root) || !filepath.IsLocal(rel) || rel == "." || strings.Contains(path, "\\") {
		return fseffect.Location{}, fmt.Errorf("invalid rewind location")
	}
	return fseffect.Location{Root: root, Rel: rel}, nil
}

func matchState(root string, v sourceledger.RestorableVersion) error {
	loc, err := location(root, v.Path)
	if err != nil {
		return err
	}
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = rootHandle.Close() }()
	info, statErr := rootHandle.Lstat(loc.Rel)
	if v.State == api.SourceVersionStateLink {
		if statErr != nil {
			return statErr
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("rewind expected a symbolic link: %s", v.Path)
		}
		text, err := rootHandle.Readlink(loc.Rel)
		if err != nil {
			return err
		}
		if textfile.SHA256([]byte(text)) != v.SHA256 {
			return fmt.Errorf("rewind link changed: %s", v.Path)
		}
		return nil
	}
	if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("rewind refuses a replaced symlink: %s", v.Path)
	}
	if v.State == api.SourceVersionStateAbsent && errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	if statErr != nil {
		return statErr
	}
	f, err := fseffect.OpenRead(loc)
	if v.State == api.SourceVersionStateAbsent {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if f != nil {
			_ = f.Close()
		}
		return fmt.Errorf("rewind expected absent path %s", v.Path)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || v.State != api.SourceVersionStateContent {
		return fmt.Errorf("rewind requires a retained regular file: %s", v.Path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(len(v.Content))+1))
	if err != nil {
		return err
	}
	if textfile.SHA256(raw) != v.SHA256 {
		return fmt.Errorf("rewind content changed: %s", v.Path)
	}
	return nil
}

var (
	testHookBeforeRenameRemove func()
	testHookBeforeRemoveCommit func() error
)

func pubStatePtr(s fseffect.PublicationState) *fseffect.PublicationState {
	return &s
}

func removeState(root string, v sourceledger.RestorableVersion) (*fseffect.PublicationState, error) {
	loc, err := location(root, v.Path)
	if err != nil {
		return pubStatePtr(fseffect.PublicationNotCommitted), err
	}
	if v.State == api.SourceVersionStateLink {
		pub, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveLink, Location: loc, LinkSHA256: v.SHA256})
		return pubStatePtr(pub), err
	}
	pub, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: loc, BeforeCommit: func(target fseffect.Target) error {
		if testHookBeforeRemoveCommit != nil {
			if hookErr := testHookBeforeRemoveCommit(); hookErr != nil {
				return hookErr
			}
		}
		// The descriptor held by fseffect confines the last check and unlink.
		file, err := target.Open()
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, int64(len(v.Content))+1))
		_ = file.Close()
		if readErr != nil {
			return readErr
		}
		if textfile.SHA256(raw) != v.SHA256 {
			return fmt.Errorf("rewind file changed: %s", v.Path)
		}
		return nil
	}})
	return pubStatePtr(pub), err
}

func replaceState(root string, before, after sourceledger.RestorableVersion, mode uint32, allowedRoots []string) (*fseffect.PublicationState, error) {
	loc, err := location(root, after.Path)
	if err != nil {
		return pubStatePtr(fseffect.PublicationNotCommitted), err
	}
	if textfile.SHA256(after.Content) != after.SHA256 {
		return pubStatePtr(fseffect.PublicationNotCommitted), fmt.Errorf("rewind retained content failed integrity verification")
	}
	if after.State == api.SourceVersionStateLink {
		if len(allowedRoots) == 0 {
			allowedRoots = []string{root}
		}
		if err := projectpaths.AdmitLinkTargetRoots(filepath.Join(root, filepath.FromSlash(after.Path)), string(after.Content), allowedRoots); err != nil {
			return pubStatePtr(fseffect.PublicationNotCommitted), err
		}
		pub, err := fseffect.Link(fseffect.LinkRequest{Location: loc, Target: string(after.Content), Replace: before.State != api.SourceVersionStateAbsent, BeforeCommit: func(fseffect.Target) error {
			return matchState(root, before)
		}})
		return pubStatePtr(pub), err
	}
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:     loc,
		Source:       bytes.NewReader(after.Content),
		Mode:         os.FileMode(mode),
		DirMode:      0o755,
		NoReplace:    before.State == api.SourceVersionStateAbsent,
		BeforeCommit: func(_ fseffect.Target, _ fseffect.Result) error { return matchState(root, before) },
	})
	pub := res.Publication
	var pubErr *fseffect.PublicationError
	if errors.As(err, &pubErr) {
		pub = pubErr.Publication
	}
	return &pub, err
}

// A rename publishes the target only while absent so an external file at the
// destination is never adopted, then removes the source path. If removing the
// source fails, the newly written target is taken back while it still matches
// our exact content so the step remains cleanly not committed; if taking back
// the target also fails, both paths are named as diverged.
func transition(f File, before, after sourceledger.RestorableVersion) (*fseffect.PublicationState, error) {
	if before.Path == after.Path {
		if before.State == after.State && before.SHA256 == after.SHA256 {
			if err := matchState(f.RootPath, after); err != nil {
				return pubStatePtr(fseffect.PublicationNotCommitted), err
			}
			return nil, nil
		}
		if after.State == api.SourceVersionStateAbsent {
			return removeState(f.RootPath, before)
		}
		return replaceState(f.RootPath, before, after, f.Mode, f.AllowedRoots)
	}
	if before.State != after.State || !before.State.IsContentBearing() {
		return pubStatePtr(fseffect.PublicationNotCommitted), fmt.Errorf("rewind location transition requires content at both endpoints")
	}
	absent := after
	absent.State = api.SourceVersionStateAbsent
	absent.SHA256 = ""
	absent.Content = nil
	if err := matchState(f.RootPath, before); err != nil {
		return pubStatePtr(fseffect.PublicationNotCommitted), err
	}
	if pub, err := replaceState(f.RootPath, absent, after, f.Mode, f.AllowedRoots); err != nil {
		if pub == nil || !pub.Committed() {
			if pub != nil && *pub == fseffect.PublicationUnknown {
				return pubStatePtr(fseffect.PublicationUnknown), err
			}
			return pubStatePtr(fseffect.PublicationNotCommitted), err
		}
		// Target was published but directory sync failed; try to take it back
		// so the operation does not strand both paths.
		if _, undoErr := removeState(f.RootPath, after); undoErr != nil {
			return pubStatePtr(fseffect.PublicationUnknown), fmt.Errorf("rewind rename diverged between %s and %s: %w", before.Path, after.Path, errors.Join(err, undoErr))
		}
		return pubStatePtr(fseffect.PublicationNotCommitted), err
	}
	if testHookBeforeRenameRemove != nil {
		testHookBeforeRenameRemove()
	}
	remPub, remErr := removeState(f.RootPath, before)
	if remErr == nil {
		return remPub, nil
	}
	if remPub != nil && remPub.Committed() {
		return remPub, remErr
	}
	if _, undoErr := removeState(f.RootPath, after); undoErr != nil {
		return pubStatePtr(fseffect.PublicationUnknown), fmt.Errorf("rewind rename diverged between %s and %s: %w", before.Path, after.Path, errors.Join(remErr, undoErr))
	}
	if remPub != nil && *remPub == fseffect.PublicationUnknown {
		return pubStatePtr(fseffect.PublicationUnknown), fmt.Errorf("rewind rename diverged between %s and %s: %w", before.Path, after.Path, remErr)
	}
	return pubStatePtr(fseffect.PublicationNotCommitted), remErr
}
