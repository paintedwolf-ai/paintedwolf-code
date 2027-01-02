package sessions

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

// bindPythonChanges lets decided changes of Python programs finish at the start
// of the engine and before a session database is opened.
func bindPythonChanges(mgr *session.Host, deps Dependencies) {
	commands := deps.Execution.Host.Commands
	mgr.Stops.Recovery.SetCallRecords(callRecords{CommandServices: commands, workers: mgr.WorkerRecords}, deps.Execution.Rejections)
	python := commands.PortablePython()
	if python == nil {
		return
	}
	mgr.Workspace.FinishDecided(python.Settlements())
	commands.BindPythonChanges(toolhost.PythonChangePlaces{
		Databases: mgr.Workspace.DecidedDatabases,
		ToolContext: func(ctx context.Context, sessionID, profile string) (tools.ToolContext, error) {
			sess, err := deps.Storage.Sessions.Sessions.Get(ctx, sessionID)
			if err != nil {
				return tools.ToolContext{}, err
			}
			if sess == nil {
				return tools.ToolContext{}, fmt.Errorf("session %s: %w", sessionID, portablepython.ErrSettlementPlaceGone)
			}
			return mgr.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
		},
	})
}
