package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// CallerQuery words caller queries against the workspace database of the
// manifest's root. It returns nil when the reader of ctx has no such database
// or cannot query one.
func (p workspaceManifestProvider) CallerQuery(ctx context.Context, manifest navcapture.CaptureManifest) sourcenav.CallerQuery {
	if p.getSession == nil || p.databaseFrame == nil {
		return nil
	}
	sess, err := p.getSession(ctx, manifest.BindingSession)
	if err != nil || sess == nil {
		return nil
	}
	operand := databaseOperand(ctx, p.databaseFrame(ctx, sess), manifest.RootID)
	if operand == "" {
		return nil
	}
	probe, ok := callersCall(operand, "path", "name")
	if !ok {
		return nil
	}
	if _, reachable := toolreach.FromContext(ctx).Sequence(ctx, probe); !reachable {
		return nil
	}
	return func(path, name string) string {
		if !graph.ListsCalls(filekind.LanguageForPath(path)) {
			return ""
		}
		call, _ := callersCall(operand, path, name)
		command, _ := call.Args[toolreach.ProgramTool].(string)
		return command
	}
}

// databaseOperand returns the command word for a root's database, or an empty
// string when the frame does not show one.
func databaseOperand(ctx context.Context, frame *workspace.Frame, rootID string) string {
	entries, err := frame.Visible(ctx)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.RootID() == rootID {
			operand, _, _ := frame.Operand(rootID, entry.Label)
			return operand
		}
	}
	return ""
}

// callersCall lists the calls bound to the function that path declares under
// name.
func callersCall(operand, path, name string) (toolreach.Call, bool) {
	query := "SELECT c.path, c.line, c.caller FROM calls c JOIN definitions d ON d.id = c.callee_id WHERE d.path = " +
		sqlText(path) + " AND d.name = " + sqlText(name) + " ORDER BY c.path, c.line"
	return toolreach.ProgramCallWithOperands([]string{"sqlite3", operand, query}, []int{1})
}

func sqlText(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
