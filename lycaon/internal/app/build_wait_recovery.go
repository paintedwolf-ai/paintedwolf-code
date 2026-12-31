package app

import (
	"context"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func (b *serveBuilder) wireWaitRecovery(subscriptions *loopwake.WaitSubscriptions, store *awaitstore.Store, queryEngine *queryengine.Engine) error {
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
				return commands.RecoverProgramPublications(ctx, b.programOutputDirectory)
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
		Run:   b.askOwedSessions,
	}
	if queryEngine != nil {
		queries := bootrecovery.Entry{
			Name: "watch-query-subscriptions", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{leases.Name},
			Run: func(ctx context.Context) error {
				_, err := queryEngine.RestoreFromStore(ctx)
				return err
			},
		}
		if err := b.registerRecovery(queries); err != nil {
			return err
		}
		// A session is asked what it is owed once its queries are back.
		owed.After = append(owed.After, queries.Name)
	}
	return b.registerRecovery(owed)
}

// askOwedSessions starts the turns the last process left owed.
func (b *serveBuilder) askOwedSessions(ctx context.Context) error {
	sessions, err := owedresults.SessionsToAsk(ctx, b.storage.Database)
	if err != nil {
		return err
	}
	for _, sessionID := range sessions {
		b.sessions.Manager.Coordinator.Owed.Ask(ctx, sessionID)
	}
	return nil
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
