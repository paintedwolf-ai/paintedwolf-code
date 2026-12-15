package command

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// DeviceOperand preserves ordinary SQLite's external identity and permissions.
// Unsupported switches cannot turn a protected operand into an external argv.
func (d *ProgramDispatcher) DeviceOperand(spec toolcontract.CommandSpecification, fields commandprogram.Fields) bool {
	if spec.Name != "sqlite3" {
		return false
	}
	argv := fields.Values()
	opts, err := shell.Parse(argv[1:])
	if projectpaths.DatabaseAddress(d.paths, opts.Operand) {
		return false
	}
	for _, word := range fields[1:] {
		for _, missing := range word.UnsetExpansions() {
			if workspace.NamespaceName(missing.Name) {
				return false
			}
		}
	}
	return err == nil || !projectpaths.DatabaseMention(d.paths, argv[1:])
}

// DatabaseWritable uses the narrowed command surface, including Ask mode and
// dispatch under a read-only profile. Scratch access cannot widen this decision.
func (d *ProgramDispatcher) DatabaseWritable() bool {
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return d.run != nil && !d.run.tc.Source.ReadOnly && !d.run.tc.Source.AskMode && d.run.surface.AllowsEffects(mutation)
}

// DatabaseOnly accepts only a single direct operation. Embedded commands,
// substitutions, redirections, pipelines and earlier effects cannot establish
// a safe next command from the database statement's own receipt alone.
func (d *ProgramDispatcher) DatabaseOnly(req commandprogram.OperationRequest) bool {
	if d == nil || d.run == nil || req.Invocation.SourceUnitID != "submitted" || req.Invocation.Span.StartByte != 0 || req.Invocation.Span.EndByte != len(d.run.source) {
		return false
	}
	simple, ok := req.Statement.Command.(commandsurface.SimpleCommand)
	if !ok || len(simple.Assignments) > 0 || len(req.Statement.Redirects) > 0 || req.Statement.Background || req.Statement.Negated {
		return false
	}
	for _, word := range simple.Words {
		if !plainDatabaseWord(word.Parts) {
			return false
		}
	}
	return true
}
func plainDatabaseWord(parts []commandsurface.WordNode) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case commandsurface.LiteralPart, commandsurface.SingleQuotedPart:
		case commandsurface.DoubleQuotedPart:
			if !plainDatabaseWord(p.Parts) {
				return false
			}
		case commandsurface.ParameterPart:
			if p.Operator != "" || p.Subscript != "" || p.Index != nil || p.Slice != nil || len(p.Words()) > 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// databaseDeviceAllowed never grants permission. The external path still
// requires the full device policy and launch boundary.
func (d *ProgramDispatcher) databaseDeviceAllowed(ctx context.Context, argv []string) bool {
	if len(argv) < 2 || d.paths.ToolContext().Host.Databases == nil {
		return true
	}
	name := strings.ToLower(filepath.Base(argv[0]))
	if name != "sqlite3" && name != "sqlite3.exe" {
		return true
	}
	opts, _ := shell.Parse(argv[1:])
	return d.paths.DeviceDatabaseAllowed(ctx, opts.Operand)
}
