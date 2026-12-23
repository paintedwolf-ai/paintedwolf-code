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

// ResultOutputsSubdir is the session output subdirectory for generalized
// shortened result views: @output/results/<host-id>/body.{txt,json}.
const ResultOutputsSubdir = "results"

// OutputFolderRel reports a path that is the session output folder itself or a
// folder of views below it, not one file.
func OutputFolderRel(rel string) bool {
	rel = strings.Trim(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	if rel == "" || rel == "." {
		return true
	}
	family, _, _ := strings.Cut(rel, "/")
	switch family {
	case ResultOutputsSubdir, JobOutputsSubdir, TerminalOutputsSubdir:
	default:
		return false
	}
	_, result := ParseResultOutputRel(rel)
	_, live := ParseLiveOutputRel(rel)
	return !result && !live
}

// ResultOutput identifies one shortened tool-result view under a session's
// read-only @output namespace.
type ResultOutput struct {
	HostID    string
	Extension string
}

// Path returns the slash-separated relative path under the session output dir.
func (o ResultOutput) Path() (string, error) {
	if !validOutputComponent(o.HostID) || (o.Extension != "txt" && o.Extension != "json") {
		return "", fseffect.ErrInvalidPath
	}
	return ResultOutputsSubdir + "/" + o.HostID + "/body." + o.Extension, nil
}

// ParseResultOutputRel parses a slash-separated relative path under @output.
func ParseResultOutputRel(rel string) (ResultOutput, bool) {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	rest, ok := strings.CutPrefix(rel, ResultOutputsSubdir+"/")
	if !ok {
		return ResultOutput{}, false
	}
	hostID, leaf, ok := strings.Cut(rest, "/")
	if !ok || !validOutputComponent(hostID) || strings.Contains(leaf, "/") {
		return ResultOutput{}, false
	}
	var ext string
	switch leaf {
	case "body.txt":
		ext = "txt"
	case "body.json":
		ext = "json"
	default:
		return ResultOutput{}, false
	}
	return ResultOutput{HostID: hostID, Extension: ext}, true
}

// PublishResultOutput installs screened result bytes atomically read-only in
// the session's output directory.
func PublishResultOutput(outputDir string, output ResultOutput, content io.Reader) error {
	path, err := output.Path()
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

// RemoveResultOutput deletes one materialized result view directory beneath
// outputDir. A missing directory is not an error.
func RemoveResultOutput(outputDir, hostID string) error {
	if !validOutputComponent(hostID) {
		return fseffect.ErrInvalidPath
	}
	rel := filepath.Join(ResultOutputsSubdir, hostID)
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

func validOutputComponent(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`) && !strings.ContainsRune(id, 0)
}
