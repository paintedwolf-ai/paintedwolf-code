package app

import (
	"context"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func (b *serveBuilder) wireWaitRecovery(subscriptions *loopwake.WaitSubscriptions, store *awaitstore.Store) error {
	leases := bootrecovery.Entry{
		Name: "agent-wait-leases", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: func(ctx context.Context) error { return loopwake.RecoverWaitLeases(ctx, subscriptions, store) },
	}
	var outputViews *outputviews.Manager
	if b.storage.Database != nil && b.storage.Directory != "" {
		outputViews = outputviews.New(b.storage.Database, b.storage.Directory, outputviews.DefaultMaxSessionOutputBytes)
		var manifests workspaceManifestProvider
		if b.sessions != nil && b.sessions.Manager != nil && b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil && b.sessions.Manager.Workspace != nil {
			manifests = workspaceManifestProvider{
				getSession: b.storage.Sessions.Sessions.Get,
				getRoots:   b.sessions.Manager.Workspace.Roots,
			}
		}
		outputViews.SetReachAuthorizer(manifests.authorizeReach)
		if b.sessions != nil && b.sessions.Manager != nil {
			if b.sessions.Manager.ToolContext != nil {
				b.sessions.Manager.ToolContext.SetOutputViews(outputViews)
			}
			if b.sessions.Manager.Coordinator.Tools != nil {
				b.sessions.Manager.Coordinator.Tools.OutputViews = outputViews
			}
			if b.sessions.Manager.Coordinator != nil && b.sessions.Manager.Coordinator.Feedback != nil {
				var commitEvidence func(ctx context.Context, sessionID, projectID, sourceTool, detail string, truncated bool) (string, error)
				if b.storage.Sessions != nil && b.storage.Sessions.Evidence != nil {
					commitEvidence = b.storage.Sessions.Evidence.CommitAdvisoryDetail
				}
				var screenText func(ctx context.Context, sessionID, text string) (string, error)
				if b.security != nil && b.security.Matcher != nil {
					matcher := b.security.Matcher
					screenText = func(ctx context.Context, _ string, text string) (string, error) {
						return matcher.RedactString(ctx, text), nil
					}
				}
				b.sessions.Manager.Coordinator.Feedback.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
					DataDir:                b.storage.Directory,
					OutputViews:            outputViews,
					CommitAdvisoryEvidence: commitEvidence,
					ScreenText:             screenText,
				})
				if b.sessions.Manager.ToolPolicy != nil {
					publisher := outputReachPublisher{
						dataDir:     b.storage.Directory,
						outputViews: outputViews,
						screenText:  screenText,
					}
					b.sessions.Manager.ToolPolicy.SetSourceNav(sourcenav.NewService(
						sourcecatalog.Process().Captures,
						manifests,
						publisher,
					))
				}
			}
		}
	}
	if commands := b.execution.Host.Commands; commands != nil {
		commands.SetProgramParking(loopwake.ProgramParking{Subscriptions: subscriptions})
		commands.SetProgramEffects(b.sessions.Manager.Runner.Transcript)
		commands.SetProgramPostTool(b.sessions.Manager.ToolPolicy.AfterTool)
		subscriptions.SetLostProgramResult(commands.ProgramReceiptResult)
		if outputViews != nil {
			outputViews.SetCommandRepairer(commands)
		}
		publications := bootrecovery.Entry{
			Name: "command-output-publications", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{"tool-invocations"},
			Run: func(ctx context.Context) error {
				return commands.RecoverProgramPublications(ctx, b.programOutputDirectory)
			},
		}
		if err := b.registerRecovery(publications); err != nil {
			return err
		}
		leases.After = []string{publications.Name}
	}
	if outputViews != nil {
		viewsRecovery := bootrecovery.Entry{
			Name: "session-output-views", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: append([]string(nil), leases.After...),
			Run: func(ctx context.Context) error {
				return outputViews.RecoverPending(ctx, b.programOutputDirectory)
			},
		}
		if err := b.registerRecovery(viewsRecovery); err != nil {
			return err
		}
		leases.After = []string{viewsRecovery.Name}
	}
	return b.registerRecovery(leases)
}

func (b *serveBuilder) programOutputDirectory(ctx context.Context, sessionID string) (string, error) {
	sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil || sess.ID != sessionID {
		return "", fmt.Errorf("command output session %q is unavailable", sessionID)
	}
	directories, err := b.sessions.Manager.Runner.Execution.SessionDirectories(ctx, sess)
	if err != nil {
		return "", err
	}
	output := directories.Output
	if output == "" {
		return "", fmt.Errorf("command output directory for session %q is unavailable", sessionID)
	}
	return output, nil
}
