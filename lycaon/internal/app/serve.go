package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/clisocket"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/projectliveness"
	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type runnerState struct {
	runners   []backgroundRunner
	cancel    context.CancelFunc
	runnersWG sync.WaitGroup
	profileWG sync.WaitGroup
	active    bool
}

// ServeApp holds wired serve subsystems after Build.
type ServeApp struct {
	Server               *api.Server
	Sessions             *sessions.Runtime
	Workflows            *workflows.Runtime
	Workers              *workerruntime.Runtime
	Boards               *boards.Runtime
	ProjectLiveness      *projectliveness.Tracker
	CoordinatorRuntime   *coordinator.Runtime
	AgentRegistry        *orchestration.MemoryAgentRegistry
	ToolRegistry         *tools.DefaultRegistry
	Commands             *toolhost.CommandServices
	DB                   db.ReadHandle
	Events               events.ReplayHub
	ConfigRoot           string
	ListenAddr           string
	APIToken             string
	TokenGenerated       bool
	resources            *runtimeResources
	startup              startupprotocol.Sink
	upgradeRecoveryReady func() error

	// storeClaim stops the serve loop when the store path is replaced.
	storeClaim *hostlock.Claim
	// decider is the local decision engine, closed at shutdown when it owns a process.
	decider decide.Decider

	runners runnerState
	// recovery holds every registered startup recovery entry.
	recovery *bootrecovery.Registry

	projects clisocket.Projects
	eventPub *events.Publisher
}

const (
	// serveDrainTimeout bounds the serve loop's runner and HTTP drain.
	serveDrainTimeout = 3 * time.Second
	// resourceReleaseTimeout bounds background waits and subsystem release.
	resourceReleaseTimeout = 3 * time.Second
)

// ShutdownBudget is this engine's worst-case ordered shutdown.
const ShutdownBudget = serveDrainTimeout + resourceReleaseTimeout + db.StoreShutdownFloor

// Close stops background work and releases managed resources. When work does not
// end in time, it names that work, disconnects what still brings the engine
// events, and leaves open what the work may use, the store included. Closing
// again releases the rest.
func (a *ServeApp) Close() error {
	if a == nil {
		return nil
	}
	if a.Sessions != nil && a.Sessions.Manager != nil {
		a.Sessions.Manager.BeginEngineShutdown()
	}

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), serveDrainTimeout)
	a.stopRunnersWithin(drainCtx)
	if a.Server != nil {
		a.Server.StopBackground(drainCtx)
		if err := a.Server.WaitForBackground(drainCtx); err != nil {
			slog.Warn("background work did not reach a fixed point during serve drain", "err", err)
		}
	}
	cancelDrain()

	// Resource release has its own budget; rejoin API work if the serve drain expired.
	releaseCtx, cancelRelease := context.WithTimeout(context.Background(), resourceReleaseTimeout)
	defer cancelRelease()
	if err := a.release(releaseCtx); err != nil {
		err = errors.Join(err, a.resources.disconnect(releaseCtx))
		slog.Warn("the engine could not close; its store stays open", "err", err)
		return err
	}
	a.runners.profileWG.Wait()
	a.DB = nil
	return nil
}

// release closes the resources once no runner and no background work can use
// them. Store shutdown retains its reserved cleanup floor.
func (a *ServeApp) release(ctx context.Context) error {
	err := a.waitForRunners(ctx)
	if a.Server != nil {
		err = errors.Join(err, a.Server.WaitForBackground(ctx))
	}
	if err != nil {
		return err
	}
	return a.resources.Close(ctx)
}

// serveHTTP treats the descriptor listener's cancellation as normal shutdown.
func serveHTTP(ctx context.Context, server *http.Server, listener net.Listener) error {
	err := server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) || (ctx.Err() != nil && errors.Is(err, net.ErrClosed)) {
		return nil
	}
	return err
}

var storeClaimCheckInterval = 5 * time.Second

// watchStoreClaim delivers the loss of the store claim.
func (a *ServeApp) watchStoreClaim(ctx context.Context) <-chan error {
	if a.storeClaim == nil {
		return nil
	}
	lost := make(chan error, 1)
	go func() {
		if err := a.storeClaim.Lost(ctx, storeClaimCheckInterval); errors.Is(err, hostlock.ErrStoreClaimLost) {
			lost <- err
		}
	}()
	return lost
}

// Run serves until shutdown or loss of safe store access.
func (a *ServeApp) Run(ctx context.Context) error {
	startupReady := false
	defer func() {
		if !startupReady && a.startup != nil {
			if err := a.startup.Failed("serve_failed"); err != nil {
				slog.WarnContext(ctx, "report startup failure failed", "error", err)
			}
		}
	}()
	if a.startup != nil {
		if err := a.startup.Phase(startupprotocol.PhaseBackgroundWork); err != nil {
			return fmt.Errorf("startup protocol: %w", err)
		}
	}
	stopDescriptorSamples := descriptors.Process().Monitor(ctx)
	defer stopDescriptorSamples()
	stopPerformance := observability.StartRuntimeSampler(ctx, a.resources.performanceGauges)
	defer stopPerformance()
	if err := a.startRunners(ctx); err != nil {
		return err
	}

	if os.Getenv("LYCAON_DEV_CORS") == "1" && !configdir.IsDevelopmentChannel() {
		slog.WarnContext(ctx, "LYCAON_DEV_CORS ignored outside a development channel")
	}
	if a.TokenGenerated {
		if path, err := api.WriteAPIToken(ctx, a.APIToken); err != nil {
			slog.WarnContext(ctx, "could not persist daemon api token in credential vault", "err", err)
		} else if configdir.IsDevelopmentChannel() {
			fmt.Fprintf(os.Stderr, "Painted Wolf Code: API token stored in %s (use 'pw token print' or set LYCAON_API_TOKEN to reuse)\n", path)
		}
	}

	if strings.TrimSpace(a.APIToken) == "" || a.APIToken == api.TestAPIToken {
		return fmt.Errorf("refusing to serve without a real API token (set LYCAON_API_TOKEN)")
	}
	if err := a.startProfileServer(ctx); err != nil {
		return err
	}

	if a.startup != nil {
		if err := a.startup.Phase(startupprotocol.PhaseBinding); err != nil {
			return fmt.Errorf("startup protocol: %w", err)
		}
	}
	listener, err := descriptors.Process().Listen(ctx, "tcp", a.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", a.ListenAddr, err)
	}
	a.ListenAddr = listener.Addr().String()
	if a.upgradeRecoveryReady != nil {
		if err := a.upgradeRecoveryReady(); err != nil {
			_ = listener.Close()
			return fmt.Errorf("complete upgrade recovery: %w", err)
		}
	}

	host, port, err := api.ParseListenHostPort(a.ListenAddr)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("listen address: %w", err)
	}
	if err := api.WriteDaemonManifest(host, port, os.Getpid()); err != nil {
		slog.WarnContext(ctx, "could not write daemon.json", "err", err)
	}

	if a.projects != nil && a.eventPub != nil {
		var models clisocket.LocalModels
		if a.Server != nil && a.Server.Admin.Models != nil {
			models = a.Server.Admin.Models
		}
		sock, err := clisocket.Listen(ctx, a.projects, a.eventPub, models)
		if err != nil {
			slog.WarnContext(ctx, "cli socket unavailable", "err", err)
		} else if a.resources.setCLISocket(sock) {
			slog.InfoContext(ctx, "cli socket listening", "path", sock.Path())
		}
	}
	if a.resources != nil && a.resources.mcpRegistry != nil {
		a.resources.mcpRegistry.Connections.SetAPIAccess(a.APIToken)
		if err := a.resources.mcpRegistry.Tools.Resync(ctx); err != nil {
			slog.WarnContext(ctx, "mcp resync after listen", "err", err)
		}
	}

	if !a.resources.setHTTPServer(&http.Server{
		Handler:           a.Server,
		ConnContext:       descriptors.ConnectionContext,
		IdleTimeout:       60 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
	}) {
		_ = listener.Close()
		return nil
	}

	errChan := make(chan error, 1)
	go func() {
		slog.InfoContext(ctx, "server listening", "addr", a.ListenAddr)
		if err := serveHTTP(ctx, a.resources.httpServer, listener); err != nil {
			errChan <- err
		}
	}()
	if a.startup != nil {
		if err := a.startup.Ready(port); err != nil {
			_ = listener.Close()
			return fmt.Errorf("startup protocol: %w", err)
		}
	}
	startupReady = true

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigChan)

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	parentGone := watchParentExit(watchCtx)
	claimLost := a.watchStoreClaim(watchCtx)

	var runErr error
	select {
	case err := <-errChan:
		runErr = fmt.Errorf("server error: %w", err)
	case <-a.storeFailed():
		runErr = a.resources.db.Failure()
		slog.ErrorContext(ctx, "store integrity failed; stopping the engine", "error", runErr)
	case err := <-claimLost:
		slog.ErrorContext(ctx, "store claim lost; stopping the engine", "error", err)
		runErr = err
	case sig := <-sigChan:
		slog.InfoContext(ctx, "shutdown signal received", "signal", sig.String())
	case <-parentGone:
		slog.InfoContext(ctx, "shutdown after spawning process exited")
	case <-ctx.Done():
		slog.InfoContext(ctx, "shutdown context canceled")
	}

	stopWatch()
	if parentGone != nil {
		<-parentGone
	}

	// Settle active turns before background cancellation.
	if a.Sessions != nil && a.Sessions.Manager != nil {
		a.Sessions.Manager.BeginEngineShutdown()
	}
	if closer, ok := a.decider.(io.Closer); ok {
		_ = closer.Close()
	}

	a.Server.StopBackground(context.WithoutCancel(ctx))

	// One deadline covers runner and HTTP draining.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveDrainTimeout)
	defer cancel()
	a.stopRunnersWithin(shutdownCtx)
	if err := a.resources.httpServer.Shutdown(shutdownCtx); err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}
