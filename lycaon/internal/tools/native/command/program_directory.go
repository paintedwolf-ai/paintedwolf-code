package command

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var (
	_ commandprogram.DirectoryFrame  = (*ProgramDispatcher)(nil)
	_ projectpaths.ProgramPathsFrame = (*ProgramDispatcher)(nil)
)

// Directory is this frame's absolute working directory, which PWD holds.
func (d *ProgramDispatcher) Directory() string { return d.paths.Directory() }

// ProgramPaths returns this frame's bound directory authority.
func (d *ProgramDispatcher) ProgramPaths() *projectpaths.ProgramPaths { return d.paths }
