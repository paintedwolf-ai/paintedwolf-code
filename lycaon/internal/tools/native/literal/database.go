package literal

import (
	"io/fs"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// databaseListings seals the exact operand-to-virtual-address mapping used
// by both review and execution. The command keeps its native operation, argv
// and review operands. Only actual device paths belong in PathTargets.
type databaseListings map[string]string

func (l *databaseListings) bind(paths *projectpaths.ProgramPaths, operand string) (bool, error) {
	abs, managed := projectpaths.DatabasePath(paths, operand)
	if !managed {
		return false, nil
	}
	if abs == "" {
		return true, workspace.ErrUnavailable
	}
	if abs != projectpaths.DatabaseDir(paths.ToolContext()) {
		if _, _, err := projectpaths.DatabaseOperand(paths, operand); err != nil {
			return true, err
		}
	}
	if *l == nil {
		*l = make(databaseListings)
	}
	(*l)[operand] = abs
	return true, nil
}

func (inv *invocation) databaseFile(e workspace.Entry, metadata bool) (fseffect.EntryStat, error) {
	stat := fseffect.EntryStat{Name: e.Name, Mode: 0400, ModTime: time.Unix(0, 0)}
	if metadata {
		tc := inv.paths.ToolContext()
		info, err := tc.Host.Databases.Metadata(inv.ctx, projectpaths.DatabaseDir(tc), e, projectpaths.DatabaseBudget{Memory: inv.owners.Revisions.Memory})
		if err != nil {
			return fseffect.EntryStat{}, workspace.ErrUnavailable
		}
		stat.Size = info.Size
		if !info.UpdatedAt.IsZero() {
			stat.ModTime = info.UpdatedAt
		}
	}
	return stat, nil
}
func (inv *invocation) databaseEntry(operand string, metadata bool) (projectpaths.BoundPath, fseffect.EntryStat, error) {
	abs, managed := projectpaths.DatabasePath(inv.paths, operand)
	var bound projectpaths.BoundPath
	var stat fseffect.EntryStat
	if !managed || abs == "" || inv.listings[operand] != abs || inv.tc.Host.Databases != inv.paths.ToolContext().Host.Databases {
		return bound, stat, workspace.ErrUnavailable
	}
	if abs == projectpaths.DatabaseDir(inv.paths.ToolContext()) {
		dir, _, err := inv.paths.DatabaseDirectory(inv.ctx, operand)
		return dir, fseffect.EntryStat{Name: filepath.Base(abs), Mode: fs.ModeDir | 0500, ModTime: time.Unix(0, 0)}, err
	}
	_, entry, err := projectpaths.DatabaseOperand(inv.paths, operand)
	if err != nil {
		return bound, stat, err
	}
	if err := inv.paths.ToolContext().Host.Databases.Guard(inv.ctx, []string{entry.Key}, func() error { return nil }); err != nil {
		return bound, stat, err
	}
	stat, err = inv.databaseFile(entry, metadata)
	return bound, stat, err
}
func (inv *invocation) databaseChildren(opts lsOptions, visited *int64, maximum int64) ([]lsEntry, bool, error) {
	entries, err := inv.paths.ToolContext().Host.Databases.Visible(inv.ctx)
	if err != nil {
		return nil, false, err
	}
	*visited += int64(len(entries))
	if maximum > 0 && *visited > maximum {
		return nil, false, tools.CommandLimitExceeded("traversal_visits", maximum, *visited)
	}
	children := make([]lsEntry, 0, len(entries))
	for _, e := range entries {
		stat, err := inv.databaseFile(e, opts.needsMetadata())
		if err != nil {
			return nil, false, err
		}
		children = append(children, lsEntry{name: e.Name, stat: stat, database: filepath.Join(projectpaths.DatabaseDir(inv.paths.ToolContext()), e.Name)})
	}
	return children, true, nil
}
