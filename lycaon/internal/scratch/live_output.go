package scratch

import (
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

const (
	// JobOutputsSubdir is the session output subdirectory for live/ended job views:
	// @output/jobs/<host-id>/{output.txt,network.jsonl,status.json}.
	JobOutputsSubdir = "jobs"
	// TerminalOutputsSubdir is the session output subdirectory for live/ended PTY views:
	// @output/terminals/<host-id>/{terminal.txt,status.json}.
	TerminalOutputsSubdir = "terminals"
)

// LiveOutputFile identifies one read-only file inside a job or terminal output
// directory under a session's @output namespace.
type LiveOutputFile struct {
	Subdir string // JobOutputsSubdir or TerminalOutputsSubdir
	HostID string
	Leaf   string
}

// Path returns the slash-separated relative path under the session output dir.
func (f LiveOutputFile) Path() (string, error) {
	if !validLiveOutputFile(f) {
		return "", fseffect.ErrInvalidPath
	}
	return f.Subdir + "/" + f.HostID + "/" + f.Leaf, nil
}

// LiveOutputDirRel returns the relative directory path (with trailing slash)
// for a job or terminal host ID under @output.
func LiveOutputDirRel(subdir, hostID string) (string, error) {
	if (subdir != JobOutputsSubdir && subdir != TerminalOutputsSubdir) || !validOutputComponent(hostID) {
		return "", fseffect.ErrInvalidPath
	}
	return subdir + "/" + hostID + "/", nil
}

// ParseLiveOutputRel parses a slash-separated relative path under @output into
// a LiveOutputFile if it addresses a valid job or terminal output leaf.
func ParseLiveOutputRel(rel string) (LiveOutputFile, bool) {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	var subdir, rest string
	switch {
	case strings.HasPrefix(rel, JobOutputsSubdir+"/"):
		subdir = JobOutputsSubdir
		rest = strings.TrimPrefix(rel, JobOutputsSubdir+"/")
	case strings.HasPrefix(rel, TerminalOutputsSubdir+"/"):
		subdir = TerminalOutputsSubdir
		rest = strings.TrimPrefix(rel, TerminalOutputsSubdir+"/")
	default:
		return LiveOutputFile{}, false
	}
	hostID, leaf, ok := strings.Cut(rest, "/")
	if !ok || strings.Contains(leaf, "/") {
		return LiveOutputFile{}, false
	}
	candidate := LiveOutputFile{Subdir: subdir, HostID: hostID, Leaf: leaf}
	if !validLiveOutputFile(candidate) {
		return LiveOutputFile{}, false
	}
	return candidate, true
}

func validLiveOutputFile(f LiveOutputFile) bool {
	if !validOutputComponent(f.HostID) {
		return false
	}
	switch f.Subdir {
	case JobOutputsSubdir:
		return f.Leaf == "output.txt" || f.Leaf == "network.jsonl" || f.Leaf == "status.json"
	case TerminalOutputsSubdir:
		return f.Leaf == "terminal.txt" || f.Leaf == "status.json"
	default:
		return false
	}
}

// PublishLiveOutputFile atomically replaces one read-only live output file in
// the session's output directory.
func PublishLiveOutputFile(outputDir string, file LiveOutputFile, content io.Reader) error {
	path, err := file.Path()
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: outputDir, Rel: filepath.FromSlash(path)},
		Source:   content,
		Mode:     0o444,
		DirMode:  0o700,
	})
	return err
}

// RemoveLiveOutputFile deletes one materialized live output leaf file beneath
// outputDir without disturbing sibling leaves or the parent directory.
// It uses file-only guarded removal and refuses to delete a substituted directory.
func RemoveLiveOutputFile(outputDir string, file LiveOutputFile) error {
	path, err := file.Path()
	if err != nil {
		return err
	}
	err = fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: outputDir, Rel: filepath.FromSlash(path)},
		BeforeCommit: func(target fseffect.Target) error {
			info, statErr := target.Lstat()
			if statErr != nil {
				return statErr
			}
			if !info.Mode().IsRegular() {
				return fseffect.ErrInvalidPath
			}
			return nil
		},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveLiveOutput deletes one job or terminal output directory beneath
// outputDir. A missing directory is not an error.
func RemoveLiveOutput(outputDir, subdir, hostID string) error {
	if (subdir != JobOutputsSubdir && subdir != TerminalOutputsSubdir) || !validOutputComponent(hostID) {
		return fseffect.ErrInvalidPath
	}
	rel := filepath.Join(subdir, hostID)
	abs := filepath.Join(outputDir, rel)
	identity, err := fspath.EntryIdentity(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = fseffect.RemoveTreeGuarded(fseffect.Location{Root: outputDir, Rel: rel}, identity)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
