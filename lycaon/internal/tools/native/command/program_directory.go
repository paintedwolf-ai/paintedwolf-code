package command

import "github.com/lycaon/lycaon/internal/commandprogram"

var _ commandprogram.DirectoryFrame = (*ProgramDispatcher)(nil)

// Directory is this frame's absolute working directory, which PWD holds.
func (d *ProgramDispatcher) Directory() string { return d.paths.Directory() }
