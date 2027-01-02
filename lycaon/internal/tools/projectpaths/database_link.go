package projectpaths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func (p BoundPath) checkDatabaseLink(root *fseffect.ReadRoot) error {
	if p.protectLink == nil {
		return nil
	}
	match, err := root.LinkedIdentity(p.exactRelative)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return PathOperationError(p.Resolved.DisplayPath, err)
	}
	if match == nil {
		return nil
	}
	return p.protectLink(match)
}

// DeviceDatabaseOperand returns the decoded file and whether the device may
// handle it. An unknown option can consume a value, so only a managed address
// can be recognized in an undecoded argument list.
func DeviceDatabaseOperand(paths *ProgramPaths, args []string) (string, bool) {
	opts, err := shell.Parse(args)
	if err != nil {
		_, mentioned := databaseWord(paths, args)
		return "", !mentioned
	}
	if DatabaseAddress(paths, opts.Operand) {
		return "", false
	}
	return opts.Operand, true
}

// MissingReadOnlyDatabaseFile reports whether args invoke sqlite3 -readonly on
// a workspace path where no file exists. Such a call cannot open a device
// database and is answered by the native database owner with the databases that
// exist rather than as an external program.
func MissingReadOnlyDatabaseFile(paths *ProgramPaths, args []string) bool {
	if paths == nil {
		return false
	}
	opts, err := shell.Parse(args)
	if err != nil || !opts.ReadOnly {
		return false
	}
	operand := opts.Operand
	if operand == "" || operand == ":memory:" || IsNullOperand(operand) || DatabaseAddress(paths, operand) {
		return false
	}
	if decoded, uri := databaseURI(operand); uri {
		operand = decoded
	}
	bound, err := paths.Bind(context.Background(), operand, false)
	if err != nil {
		return false
	}
	root, err := bound.openRoot()
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	_, err = root.Stat(bound.exactRelative, true, nil)
	return errors.Is(err, os.ErrNotExist)
}

// CheckDeviceDatabase consults held metadata only for the decoded file
// operand. Resolution here must neither create the file nor issue a grant.
func (p *ProgramPaths) CheckDeviceDatabase(ctx context.Context, argv []string) error {
	if len(argv) < 2 || p.context.Host.Databases == nil {
		return nil
	}
	if !toolcontract.IsSessionDatabaseCommand(strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe")) {
		return nil
	}
	operand, device := DeviceDatabaseOperand(p, argv[1:])
	if !device {
		word, _ := DatabaseMentioned(p, argv)
		return databaseRefusal(p, word, DatabaseLaunch)
	}
	if decoded, uri := databaseURI(operand); uri {
		operand = decoded
	}
	if operand == "" || operand == ":memory:" || IsNullOperand(operand) {
		return nil
	}
	if DatabasePrivate(p, operand) {
		return DatabasePrivateRefusal(p.context, p.boundary, operand)
	}
	bound, err := p.Bind(ctx, operand, false)
	if err != nil {
		return PathOperationError(operand, err)
	}
	root, err := bound.openRoot()
	if err != nil {
		return PathOperationError(operand, err)
	}
	defer func() { _ = root.Close() }()
	return bound.checkDatabaseLink(root)
}

// OpenSessionFile checks reached metadata through the same read root used to
// acquire bytes, including captured revisions and shared survey walks.
func OpenSessionFile(ctx context.Context, tc tools.ToolContext, resolved Resolved, root *fseffect.ReadRoot) (*os.File, error) {
	loc := resolved.EffectLocation()
	if tc.Host.Databases == nil {
		if root == nil {
			return fseffect.OpenRead(loc)
		}
		return root.Open(loc.Rel)
	}
	if root == nil {
		var err error
		root, err = fseffect.OpenReadRoot(loc.Root)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
	}
	if err := checkSessionFile(ctx, tc, resolved, root); err != nil {
		return nil, err
	}
	return root.Open(loc.Rel)
}

func checkResolvedLink(ctx context.Context, tc tools.ToolContext, resolved Resolved) error {
	if tc.Host.Databases == nil {
		return nil
	}
	root, err := fseffect.OpenReadRoot(resolved.EffectLocation().Root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return checkSessionFile(ctx, tc, resolved, root)
}

// checkUnfollowedEntry checks an entry that a write replaces. A link there is
// replaced itself, so where it leads does not matter.
func checkUnfollowedEntry(ctx context.Context, tc tools.ToolContext, entry Resolved) error {
	if info, err := os.Lstat(entry.Abs); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return checkResolvedLink(ctx, tc, entry)
	}
	if tc.Host.Databases.Protects(entry.Abs) {
		return DatabasePrivateRefusal(tc, nil, entry.DisplayPath)
	}
	return nil
}

func checkSessionFile(ctx context.Context, tc tools.ToolContext, resolved Resolved, root *fseffect.ReadRoot) error {
	if tc.Host.Databases.Protects(resolved.Abs) {
		return DatabasePrivateRefusal(tc, nil, resolved.DisplayPath)
	}
	p := BoundPath{Resolved: resolved, exactRelative: resolved.EffectLocation().Rel, protectLink: storageProtection(ctx, tc, nil, resolved)}
	return p.checkDatabaseLink(root)
}

func storageProtection(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, resolved Resolved) func(func(os.FileInfo) bool) error {
	frame := tc.Host.Databases
	if frame == nil {
		return nil
	}
	return func(matches func(os.FileInfo) bool) error {
		protected, err := frame.ProtectsLink(ctx, matches)
		if err != nil || protected {
			return DatabasePrivateRefusal(tc, boundary, resolved.DisplayPath)
		}
		return nil
	}
}
