package scratch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// ErrHandoverMissing reports a copy that is no longer there for its receiver.
var ErrHandoverMissing = errors.New("a file copied for this worker is no longer there")

// HandoverEntry is one file or folder that a session gives to a new one.
type HandoverEntry struct {
	// Name is where the receiver finds it, directly in its scratch.
	Name string `json:"name"`
	// Source is its path below the giver's scratch.
	Source string `json:"source"`
}

// HandoverLinkError reports a link that leads out of the file or folder named
// for a handover.
type HandoverLinkError struct {
	// Link is its path below the giver's scratch.
	Link string
}

func (e *HandoverLinkError) Error() string {
	return fmt.Sprintf("%q leads out of what was named for the worker", e.Link)
}

func handoverRel(jobID string, name ...string) string {
	return filepath.Join(append([]string{enginepaths.ScratchHandoverDirName, jobID}, name...)...)
}

// StageHandover copies entries out of a session's scratch. The receiver has no
// folder yet, so the copies wait under the state root, where no session reads.
// A failed copy leaves nothing behind.
func (f *Folders) StageHandover(ctx context.Context, giverSessionID, jobID string, entries []HandoverEntry) (err error) {
	if _, err := f.sessionID(jobID); err != nil {
		return err
	}
	giver, err := f.DirectoriesFor(ctx, giverSessionID)
	if err != nil {
		return err
	}
	source, err := os.OpenRoot(giver.Scratch)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	if err := f.DiscardHandover(jobID); err != nil {
		return err
	}
	if _, err := fseffect.MkdirAll(fseffect.Location{Root: f.stateRoot, Rel: handoverRel(jobID)}, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, f.DiscardHandover(jobID))
		}
	}()
	destination, err := os.OpenRoot(filepath.Join(f.stateRoot, handoverRel(jobID)))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, destination.Close()) }()
	for _, entry := range entries {
		if !fspath.DirectChild(entry.Name) {
			return fmt.Errorf("%w: %q", fseffect.ErrInvalidPath, entry.Name)
		}
		if err := stageEntry(ctx, source, entry, destination); err != nil {
			return err
		}
	}
	return nil
}

func stageEntry(ctx context.Context, scratch *os.Root, entry HandoverEntry, destination *os.Root) error {
	named, from, err := openHandover(scratch, entry)
	if err != nil {
		return err
	}
	return errors.Join(nameLink(entry, copyHandover(ctx, named, from, destination, entry.Name)), named.Close())
}

// CheckHandover reports a *HandoverLinkError for an entry that StageHandover
// would refuse for a link, and copies nothing.
func CheckHandover(ctx context.Context, scratchDir string, entry HandoverEntry) (err error) {
	scratch, err := os.OpenRoot(scratchDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, scratch.Close()) }()
	named, from, err := openHandover(scratch, entry)
	if err != nil || from != "." {
		if named != nil {
			err = errors.Join(err, named.Close())
		}
		return err
	}
	err = fs.WalkDir(named.FS(), ".", func(at string, item fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err == nil && item.Type()&fs.ModeSymlink != 0 {
			err = linkStaysInside(named, filepath.FromSlash(at))
		}
		return err
	})
	return errors.Join(nameLink(entry, err), named.Close())
}

// openHandover opens a named folder as the place its links must stay in, or the
// folder that holds a named file. A named link is refused: what it leads to was
// not named.
func openHandover(scratch *os.Root, entry HandoverEntry) (root *os.Root, from string, err error) {
	source := filepath.FromSlash(entry.Source)
	info, err := scratch.Lstat(source)
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", &HandoverLinkError{Link: entry.Source}
	}
	from = "."
	if !info.IsDir() {
		source, from = filepath.Split(source)
	}
	root, err = scratch.OpenRoot(filepath.Clean(source))
	return root, from, err
}

// linkStaysInside refuses a link whose target, followed through every further
// link, is not inside named. One that leads to nothing there hands nothing over.
func linkStaysInside(named *os.Root, link string) error {
	if _, err := named.Stat(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &HandoverLinkError{Link: link}
	}
	return nil
}

// nameLink completes the path of a refused link inside a named folder.
func nameLink(entry HandoverEntry, err error) error {
	var outside *HandoverLinkError
	if errors.As(err, &outside) {
		return &HandoverLinkError{Link: path.Join(entry.Source, filepath.ToSlash(outside.Link))}
	}
	return err
}

func copyHandover(ctx context.Context, source *os.Root, from string, destination *os.Root, to string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := source.Lstat(from)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		if err := linkStaysInside(source, from); err != nil {
			return err
		}
		target, err := source.Readlink(from)
		if err != nil {
			return err
		}
		return destination.Symlink(target, to)
	case info.IsDir():
		return copyHandoverFolder(ctx, source, from, destination, to, info)
	case info.Mode().IsRegular():
		return copyHandoverFile(ctx, source, from, destination, to, info)
	default:
		// Sockets and pipes hold nothing to copy.
		return nil
	}
}

func copyHandoverFolder(ctx context.Context, source *os.Root, from string, destination *os.Root, to string, info os.FileInfo) error {
	dir, err := source.Open(from)
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	if err := errors.Join(err, dir.Close()); err != nil {
		return err
	}
	if err := destination.Mkdir(to, 0o700); err != nil {
		return err
	}
	for _, name := range names {
		if err := copyHandover(ctx, source, filepath.Join(from, name), destination, filepath.Join(to, name)); err != nil {
			return err
		}
	}
	// A folder its owner cannot write can be neither moved nor removed.
	return destination.Chmod(to, info.Mode().Perm()|0o700)
}

func copyHandoverFile(ctx context.Context, source *os.Root, from string, destination *os.Root, to string, info os.FileInfo) error {
	parent, err := source.OpenRoot(filepath.Dir(from))
	if err != nil {
		return err
	}
	in, err := fseffect.OpenRegularChild(parent, filepath.Base(from), info)
	if err := errors.Join(err, parent.Close()); err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	cloned, err := fileclone.CloneInto(in, destination, to)
	if err != nil {
		return err
	}
	if !cloned {
		out, err := destination.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, contextio.Reader{Context: ctx, Source: in})
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	return destination.Chmod(to, info.Mode().Perm()|0o600)
}

// DeliverHandover moves the staged copies into the receiver's scratch. Repeating
// it after an interruption moves what is left.
func (f *Folders) DeliverHandover(ctx context.Context, jobID, receiverSessionID string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	folder, err := f.SessionName(ctx, receiverSessionID)
	if err != nil {
		return err
	}
	if _, err := f.Ensure(folder); err != nil {
		return err
	}
	for _, name := range names {
		to := filepath.Join(enginepaths.ScratchDirName, folder, name)
		if _, err := os.Lstat(filepath.Join(f.stateRoot, handoverRel(jobID, name))); errors.Is(err, fs.ErrNotExist) {
			if _, err := os.Lstat(filepath.Join(f.stateRoot, to)); err != nil {
				return fmt.Errorf("%w: %s", ErrHandoverMissing, name)
			}
			continue
		}
		if err := fseffect.RenameNoReplace(f.stateRoot, handoverRel(jobID, name), to); err != nil {
			return err
		}
	}
	return f.DiscardHandover(jobID)
}

// DiscardHandover removes what is staged for a job, if anything is.
func (f *Folders) DiscardHandover(jobID string) error {
	if _, err := f.sessionID(jobID); err != nil {
		return err
	}
	identity, err := fspath.EntryIdentity(filepath.Join(f.stateRoot, handoverRel(jobID)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fseffect.RemoveTreeGuarded(fseffect.Location{Root: f.stateRoot, Rel: handoverRel(jobID)}, identity)
}

// SweepHandovers removes the copies staged for jobs that no longer take them.
func (f *Folders) SweepHandovers(ctx context.Context, unwanted func(ctx context.Context, jobID string) (bool, error)) error {
	entries, err := os.ReadDir(filepath.Join(f.stateRoot, enginepaths.ScratchHandoverDirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		remove, err := unwanted(ctx, entry.Name())
		if err == nil && remove {
			err = f.DiscardHandover(entry.Name())
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
