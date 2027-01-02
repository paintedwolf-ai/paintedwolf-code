package app

import (
	"context"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func (b *serveBuilder) wireWaitRecovery(subscriptions *loopwake.WaitSubscriptions, store *awaitstore.Store) error {
	b.workerRuntime.Queue.SetWaitLoop(subscriptions)
	leases := bootrecovery.Entry{
		Name: "agent-wait-leases", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: func(ctx context.Context) error { return loopwake.RecoverWaitLeases(ctx, subscriptions, store) },
	}
	if commands := b.execution.Host.Commands; commands != nil {
		commands.SetProgramParking(loopwake.ProgramParking{Subscriptions: subscriptions})
		commands.SetProgramEffects(b.sessions.Manager.Runner.Transcript)
		commands.SetProgramPostTool(b.sessions.Manager.ToolPolicy.AfterToolMessage)
		subscriptions.SetLostProgramResult(commands.LostProgramResult)
		publications := bootrecovery.Entry{
			Name: "command-output-publications", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{"tool-invocations"},
			Run: func(ctx context.Context) error {
				return commands.RecoverProgramPublications(ctx, programOutputDirectory(b.storage.Sessions.Sessions, b.sessions.Manager))
			},
		}
		if err := b.registerRecovery(publications); err != nil {
			return err
		}
		leases.After = []string{publications.Name}
	}
	if err := b.registerRecovery(leases); err != nil {
		return err
	}
	owed := bootrecovery.Entry{
		Name: "owed-results", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		// A resumed submission or wait shows what it covers itself.
		After: []string{"prompt-submissions", leases.Name},
		Run:   func(ctx context.Context) error { return askOwedSessions(ctx, b.storage.Database, b.sessions.Manager) },
	}
	if engine := b.queryEngine(); engine != nil {
		queries := queryRecovery(engine, leases.Name)
		if err := b.registerRecovery(queries); err != nil {
			return err
		}
		// A session is asked what it is owed once its queries are back.
		owed.After = append(owed.After, queries.Name)
	}
	return b.registerRecovery(owed)
}

func queryRecovery(engine *queryengine.Engine, after string) bootrecovery.Entry {
	return bootrecovery.Entry{
		Name: "watch-query-subscriptions", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		After: []string{after},
		Run: func(ctx context.Context) error {
			_, err := engine.RestoreFromStore(ctx)
			return err
		},
	}
}

// askOwedSessions starts the turns the last process left owed.
func askOwedSessions(ctx context.Context, database *db.Store, manager *session.Host) error {
	sessions, err := owedresults.SessionsToAsk(ctx, database)
	if err != nil {
		return err
	}
	for _, sessionID := range sessions {
		manager.Coordinator.Owed.Ask(ctx, sessionID)
	}
	return nil
}

// programOutputDirectory finds the folder for the output of a session's programs.
func programOutputDirectory(sessions sessionstore.SessionRepository, manager *session.Host) func(ctx context.Context, sessionID string) (string, error) {
	return func(ctx context.Context, sessionID string) (string, error) {
		sess, err := sessions.Get(ctx, sessionID)
		if err != nil {
			return "", err
		}
		if sess == nil || sess.ID != sessionID {
			return "", fmt.Errorf("command output session %q is unavailable", sessionID)
		}
		directories, err := manager.Runner.Execution.SessionDirectories(ctx, sess)
		if err != nil {
			return "", err
		}
		output := directories.Output
		if output == "" {
			return "", fmt.Errorf("command output directory for session %q is unavailable", sessionID)
		}
		return output, nil
	}
}
