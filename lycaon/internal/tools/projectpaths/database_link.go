package projectpaths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

// DeviceDatabaseOperand checks whether an ordinary file can be identified
// independently of the managed namespace, including under unknown flags.
func DeviceDatabaseOperand(paths *ProgramPaths, args []string) (string, bool) {
	opts, err := shell.Parse(args)
	if DatabaseAddress(paths, opts.Operand) || (err != nil && DatabaseMention(paths, args)) {
		return "", false
	}
	return opts.Operand, true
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
		return toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "external", "reason": "database operand unavailable for launch"})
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
		return err
	}
	root, err := bound.openRoot()
	if err != nil {
		return err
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
