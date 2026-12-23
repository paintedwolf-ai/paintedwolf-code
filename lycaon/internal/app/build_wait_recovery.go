package app

import (
	"context"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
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
			if b.sessions.Manager.Coordinator != nil && b.sessions.Manager.Coordinator.Tools != nil {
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
		// The process registry is created later by wireRuntimeServices.
		b.liveOutput = &appLiveOutputSink{builder: b, outputViews: outputViews}
	}
	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		commands := b.execution.Host.Commands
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
		liveViewsRecovery := bootrecovery.Entry{
			Name: "live-output-views", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{viewsRecovery.Name},
			Run: func(ctx context.Context) error {
				sessionIDs, err := b.listSessionIDs(ctx)
				if err != nil {
					return err
				}
				for _, id := range sessionIDs {
					if err := ctx.Err(); err != nil {
						return err
					}
					dir, exists, err := b.existingProgramOutputDirectory(ctx, id)
					if err != nil {
						return fmt.Errorf("live output views recovery for session %q: %w", id, err)
					}
					if !exists || dir == "" {
						continue
					}
					if err := outputViews.RecoverInterruptedLiveViews(ctx, id, dir); err != nil {
						return err
					}
				}
				return nil
			},
		}
		if err := b.registerRecovery(liveViewsRecovery); err != nil {
			return err
		}
		leases.After = []string{liveViewsRecovery.Name}
	}
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.ToolContext != nil {
		if scratchExport := b.sessions.Manager.ToolContext.ScratchExport(); scratchExport != nil {
			scratchExportRecovery := bootrecovery.Entry{
				Name: "scratch-export-intents", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
				After: append([]string(nil), leases.After...),
				Run: func(ctx context.Context) error {
					sessionIDs, err := b.listSessionIDs(ctx)
					if err != nil {
						return err
					}
					for _, id := range sessionIDs {
						if err := ctx.Err(); err != nil {
							return err
						}
						scratchDir, metaDir, exists, err := b.existingScratchExportDirectories(ctx, id)
						if err != nil {
							return fmt.Errorf("scratch export recovery for session %q: %w", id, err)
						}
						if !exists || scratchDir == "" || metaDir == "" {
							continue
						}
						if _, err := scratchExport.Recover(ctx, metaDir, scratchDir, id); err != nil {
							return fmt.Errorf("scratch export recovery for session %q: %w", id, err)
						}
					}
					return nil
				},
			}
			if err := b.registerRecovery(scratchExportRecovery); err != nil {
				return err
			}
			leases.After = []string{scratchExportRecovery.Name}
		}
	}
	return b.registerRecovery(leases)
}

type appLiveOutputSink struct {
	builder     *serveBuilder
	outputViews *outputviews.Manager
}

func (s *appLiveOutputSink) SessionOutputDir(sessionID string) (string, bool) {
	if s == nil || s.builder == nil {
		return "", false
	}
	dir, err := s.builder.programOutputDirectory(context.Background(), sessionID)
	if err != nil || dir == "" {
		return "", false
	}
	return dir, true
}

func (s *appLiveOutputSink) RetainEndedFiles(ctx context.Context, req bgprocess.LiveEndedRetention) error {
	if s == nil || s.outputViews == nil {
		return nil
	}
	return s.outputViews.RetainLiveEnded(ctx, req)
}

func (s *appLiveOutputSink) MaxSessionBytes() int64 {
	if s == nil || s.outputViews == nil {
		return outputviews.DefaultMaxSessionOutputBytes
	}
	return s.outputViews.MaxSessionBytes()
}

func (s *appLiveOutputSink) SessionRetainedBytes(ctx context.Context, sessionID string) int64 {
	if s == nil || s.outputViews == nil {
		return 0
	}
	return s.outputViews.SessionRetainedBytes(ctx, sessionID)
}

func (b *serveBuilder) listSessionIDs(ctx context.Context) ([]string, error) {
	if b == nil || b.storage.Database == nil {
		return nil, nil
	}
	rows, err := b.storage.Database.QueryContext(ctx, `SELECT id FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessionIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		sessionIDs = append(sessionIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessionIDs, nil
}

func (b *serveBuilder) existingProgramOutputDirectory(ctx context.Context, sessionID string) (string, bool, error) {
	if b == nil || b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Runner == nil || b.sessions.Manager.Runner.Execution == nil {
		return "", false, fmt.Errorf("session execution manager unavailable")
	}
	return b.sessions.Manager.Runner.Execution.ExistingSessionOutputDir(ctx, sessionID)
}

func (b *serveBuilder) existingScratchExportDirectories(ctx context.Context, sessionID string) (string, string, bool, error) {
	if b == nil || b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Runner == nil || b.sessions.Manager.Runner.Execution == nil {
		return "", "", false, fmt.Errorf("session execution manager unavailable")
	}
	return b.sessions.Manager.Runner.Execution.ExistingSessionScratchExportDirs(ctx, sessionID)
}

func (b *serveBuilder) programOutputDirectory(ctx context.Context, sessionID string) (string, error) {
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil || sess.ID != sessionID {
		return "", fmt.Errorf("command output session %q: %w", sessionID, sessionstore.ErrSessionNotFound)
	}
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Runner == nil || b.sessions.Manager.Runner.Execution == nil {
		return "", fmt.Errorf("session execution manager unavailable")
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
