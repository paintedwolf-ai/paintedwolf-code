package projectpaths

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// MissingDatabaseNamespace uses expansion provenance. An unset database
// variable must not leave an absolute device path as its suffix.
func MissingDatabaseNamespace(field commandprogram.Field) bool {
	for _, missing := range field.UnsetExpansions() {
		if workspace.NamespaceName(missing.Name) {
			return true
		}
	}
	return false
}

// PhysicalTarget preserves the originating field even when a data operand
// expands to exactly the same string as an unrelated path operand.
func PhysicalTarget(field commandprogram.Field, write bool) commandprogram.PathTarget {
	return commandprogram.PathTarget{Path: field.Value, Write: write, Unresolved: MissingDatabaseNamespace(field)}
}

// AddFileTarget leaves operands that name no device path out of device
// review. An unresolved path must still be rejected before any approval.
func AddFileTarget(targets *[]commandprogram.PathTarget, field commandprogram.Field, write bool) {
	target := PhysicalTarget(field, write)
	if target.Unresolved || DeviceOperand(field, write) {
		*targets = append(*targets, target)
	}
}

// DeviceOperand excludes empty and standard stream operands, and a <(list)
// stream its owner only reads: the evaluator holds that descriptor and admits
// each command inside the list on its own. Writes and >(list) stay reviewed.
func DeviceOperand(field commandprogram.Field, write bool) bool {
	if field.Value == "" || field.Value == "-" {
		return false
	}
	return write || !field.ProcessSubstitution().IsInput()
}

func RequireDevicePath(paths *ProgramPaths, target commandprogram.PathTarget) error {
	if target.Unresolved || DatabaseAddress(paths, target.Path) {
		return DatabaseRefusal(paths, target.Path, target.Write)
	}
	return nil
}

// DatabaseDir is an address in the command evaluator, never a host mount.
func DatabaseDir(tc tools.ToolContext) string {
	if tc.Host.Databases == nil {
		return ""
	}
	volume := filepath.VolumeName(tc.Host.SessionScratchDir)
	if volume == "" {
		for _, r := range tc.Source.Roots {
			if !r.Outside {
				volume = filepath.VolumeName(r.Path)
				if volume != "" {
					break
				}
			}
		}
	}
	return volume + string(filepath.Separator) + "@" + tc.Host.Databases.Namespace()
}

// DatabasePath resolves a virtual operand without following the host filesystem.
// The bool remains set on malformed managed paths to prevent device fallback.
func DatabasePath(p *ProgramPaths, value string) (string, bool) {
	raw, ok := databaseRaw(p, value)
	if !ok {
		return "", false
	}
	tc := p.ToolContext()
	dir := DatabaseDir(tc)
	if tc.Host.Databases.Protects(raw) {
		return "", true
	}
	managed := func(path string) bool {
		return strings.EqualFold(path, dir) || (len(path) > len(dir) && path[len(dir)] == filepath.Separator && strings.EqualFold(path[:len(dir)], dir))
	}
	if !managed(raw) && !managed(filepath.Clean(raw)) {
		return "", false
	}
	if raw != filepath.Clean(raw) || !managed(raw) {
		return "", true
	}
	return raw, true
}

// DatabaseMentioned returns the first word of a program's argv that addresses
// the namespace. A bare program name is looked up and is never a path, also
// when the working directory is the database folder.
func DatabaseMentioned(p *ProgramPaths, argv []string) (string, bool) {
	if len(argv) > 0 && filepath.Base(argv[0]) == argv[0] {
		argv = argv[1:]
	}
	return databaseWord(p, argv)
}

func databaseWord(p *ProgramPaths, args []string) (string, bool) {
	for _, word := range args {
		if _, value, ok := strings.Cut(word, "="); ok && strings.HasPrefix(word, "-") && DatabaseAddress(p, value) {
			return value, true
		}
		if DatabaseAddress(p, word) {
			return word, true
		}
	}
	return "", false
}

// DatabaseAddress includes SQLite URI aliases solely for classification.
// Never reinterpret them as a native spelling or pass them to a process.
func DatabaseAddress(p *ProgramPaths, word string) bool {
	managed := func(value string) bool {
		if p.context.Host.DatabaseFault == nil {
			_, ok := DatabasePath(p, value)
			return ok
		}
		// Without the inventory the exact label is unknown. Recognize the
		// reserved namespace grammar in both label and rooted addresses.
		raw := filepath.FromSlash(value)
		raw = raw[len(filepath.VolumeName(raw)):]
		reserved := func(path string) bool {
			label, _, _ := strings.Cut(strings.TrimLeft(filepath.ToSlash(path), "/"), "/")
			name, ok := strings.CutPrefix(label, "@")
			return ok && workspace.NamespaceName(strings.ToLower(name))
		}
		return reserved(raw) || strings.HasPrefix(raw, string(filepath.Separator)) && reserved(filepath.Clean(raw))
	}
	if managed(word) {
		return true
	}
	decoded, uri := databaseURI(word)
	if !uri {
		return false
	}
	return managed(decoded) || filepath.Separator == '\\' && managed(strings.TrimPrefix(decoded, "/"))
}

func DatabaseOperand(p *ProgramPaths, operand string) (string, workspace.Entry, error) {
	path, managed := DatabasePath(p, operand)
	tc := p.ToolContext()
	if !managed {
		return "", workspace.Entry{}, cmp.Or(tc.Host.DatabaseFault, shell.ErrUnmanagedOperand)
	}
	name, err := workspace.ManagedName(tc.Host.Databases.Namespace(), path)
	if err != nil {
		return "", workspace.Entry{}, err
	}
	e, err := tc.Host.Databases.Lookup(name)
	if err != nil {
		return "", workspace.Entry{}, err
	}
	return path, e, nil
}

// DatabaseDirectory validates the logical cwd without constructing a
// descriptor. Generic open and launch paths must still reject this address.
func (p *ProgramPaths) DatabaseDirectory(ctx context.Context, name string) (BoundPath, bool, error) {
	abs, ok := DatabasePath(p, name)
	if !ok {
		return BoundPath{}, false, nil
	}
	if abs == "" || abs != DatabaseDir(p.context) {
		return BoundPath{}, true, workspace.ErrUnavailable
	}
	if _, err := p.context.Host.Databases.Visible(ctx); err != nil {
		return BoundPath{}, true, err
	}
	return BoundPath{Resolved: Resolved{Abs: abs, DisplayPath: abs}}, true, nil
}
func (g GlobFiles) databaseEntry(ctx context.Context, name string) (commandsurface.GlobEntry, bool, error) {
	abs, ok := DatabasePath(g.Paths, name)
	if !ok {
		return commandsurface.GlobEntry{}, false, nil
	}
	dir := DatabaseDir(g.Paths.context)
	if abs != "" && abs == dir {
		_, err := g.Paths.context.Host.Databases.Visible(ctx)
		return commandsurface.GlobEntry{Name: filepath.Base(dir), Dir: true}, true, err
	}
	_, e, err := DatabaseOperand(g.Paths, name)
	if err == nil {
		err = g.Paths.context.Host.Databases.Guard(ctx, []string{e.Key}, func() error { return nil })
	}
	return commandsurface.GlobEntry{Name: e.Name}, true, err
}

type DatabaseBudget struct{ Memory *toolcontract.ProgramMemory }

func (b DatabaseBudget) Reserve(ctx context.Context, _ string, n int64) (func(), error) {
	if b.Memory == nil {
		return nil, workspace.ErrUnavailable
	}
	release, err := b.Memory.Reserve(ctx, n)
	// Only memory pressure can be remedied by evicting unpinned syntax.
	var limit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &limit) {
		return nil, errors.Join(graph.ErrLimit, err)
	}
	return release, err
}

func databaseURI(word string) (string, bool) {
	if !strings.HasPrefix(word, "file:") {
		return "", false
	}
	uri, _, _ := strings.Cut(strings.TrimPrefix(word, "file:"), "?")
	uri, _, _ = strings.Cut(uri, "#")
	decoded, err := url.PathUnescape(uri)
	if err != nil {
		decoded = uri
	}
	decoded, _, _ = strings.Cut(decoded, "\x00")
	decoded = strings.ReplaceAll(decoded, `\`, "/")
	if strings.HasPrefix(decoded, "//localhost/") {
		decoded = decoded[len("//localhost"):]
	}
	return decoded, true
}
