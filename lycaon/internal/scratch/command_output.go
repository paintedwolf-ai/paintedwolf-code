package scratch

import (
	"io"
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

// OutputView is the name a session's command environment gives its output view.
const OutputView = "$output"

// Path is the stream's location relative to the output view.
func (o CommandOutput) Path() (string, error) {
	valid := func(id string) bool { return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`) }
	validStream := o.Stream == "stdout" || o.Stream == "stderr" || (o.Stream == "effects" && o.ExecutionID == "")
	if !valid(o.ProgramID) || (o.ExecutionID != "" && !valid(o.ExecutionID)) || !validStream {
		return "", fseffect.ErrInvalidPath
	}
	if o.ExecutionID != "" {
		return o.ProgramID + "/" + o.ExecutionID + "." + o.Stream, nil
	}
	return o.ProgramID + "." + o.Stream, nil
}

// ViewPath names the stream inside the output view.
func (o CommandOutput) ViewPath() (string, error) {
	path, err := o.Path()
	if err != nil {
		return "", err
	}
	return OutputView + "/" + path, nil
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
