package scratch

import (
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// CommandOutput identifies a program stream or one of its child streams.
type CommandOutput struct {
	ProgramID   string
	ExecutionID string
	Stream      string
}

func (o CommandOutput) publishedPath() (string, bool) {
	valid := func(id string) bool { return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`) }
	validStream := o.Stream == "stdout" || o.Stream == "stderr" || (o.Stream == "effects" && o.ExecutionID == "")
	if !valid(o.ProgramID) || (o.ExecutionID != "" && !valid(o.ExecutionID)) || !validStream {
		return "", false
	}
	if o.ExecutionID != "" {
		return o.ProgramID + "/" + o.ExecutionID + "." + o.Stream, true
	}
	return o.ProgramID + "." + o.Stream, true
}

func (o CommandOutput) Path() (string, error) {
	path, ok := o.publishedPath()
	if !ok {
		return "", fseffect.ErrInvalidPath
	}
	return path, nil
}

// ParseCommandOutput reads the identity of a published copy from its Path.
func ParseCommandOutput(rel string) (CommandOutput, bool) {
	stem, stream, found := cutLast(rel, ".")
	output := CommandOutput{ProgramID: stem, Stream: stream}
	if program, execution, nested := strings.Cut(stem, "/"); nested {
		output.ProgramID, output.ExecutionID = program, execution
	}
	path, err := output.Path()
	return output, found && err == nil && path == rel
}

func cutLast(s, separator string) (before, after string, found bool) {
	if at := strings.LastIndex(s, separator); at >= 0 {
		return s[:at], s[at+len(separator):], true
	}
	return s, "", false
}

// PublishCommandOutput installs screened bytes in the session's read-only view.
func PublishCommandOutput(outputDir string, output CommandOutput, content io.Reader) error {
	path, err := output.Path()
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: outputDir, Rel: filepath.FromSlash(path)},
		Source:   content, Mode: 0o444, DirMode: 0o700,
	})
	return err
}

// RemoveCommandOutput deletes a published copy. Streams that are never published
// and copies that are gone already need nothing.
func RemoveCommandOutput(outputDir string, output CommandOutput) error {
	path, ok := output.publishedPath()
	if !ok || outputDir == "" {
		return nil
	}
	_, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: fseffect.Location{Root: outputDir, Rel: filepath.FromSlash(path)}})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
