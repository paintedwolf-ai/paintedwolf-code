package app

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/clisocket"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/workscope"
	"net"
	"net/http"
)

type runtimeResources struct {
	lifecycle *resourcelifecycle.Registry

	cliSocket     *clisocket.Server
	httpServer    *http.Server
	profileServer *http.Server
	mcpRegistry   *mcp.Runtime
	db            *db.Store

	// hold is configuration.Config.TestReleaseHold.
	hold func(name string) error
}

const (
	// runnerWork is the work of the background runners.
	runnerWork = "background-runners"
	// apiWork is the background work of the API, turns included.
	apiWork = "api-work"
)

// turnWork names what can run a turn.
var turnWork = []string{runnerWork, apiWork, "session-host"}

// resourceUsers names the users of each resource that must stay open for them. A resource that is
// not listed refuses use after its close, the database included.
var resourceUsers = map[string][]string{
	// The lock says that no engine has the store open.
	"instance-lock": {"database"},
	// A running turn asks these, and would run without the answer.
	"owned-loopback-observation":  turnWork,
	"protected-observation-paths": turnWork,
	"round-checkpoints":           turnWork,
	"session-anchor-resolver":     turnWork,
	"source-catalog-scope":        turnWork,
	"visual-bytes-resolver":       turnWork,
	// These protect whatever still runs.
	"agent-policy-roots": {resourcelifecycle.AnyResource},
	"egress-policy":      {resourcelifecycle.AnyResource},
	"secret-redactors":   {resourcelifecycle.AnyResource},
}

func newRuntimeResources() *runtimeResources {
	resources := &runtimeResources{lifecycle: resourcelifecycle.New()}
	releaseWatchers := repochange.AcquireWatcherLifetime()
	resources.Track("source-watchers", 85, releaseWatchers)
	resources.Track("debug-captures", 150, func(context.Context) error { observability.CloseDebugCaptures(); return nil })
	return resources
}

func (r *runtimeResources) Track(name string, order int, cleanup func(context.Context) error) {
	if r == nil || r.lifecycle == nil || cleanup == nil {
		return
	}
	_ = r.lifecycle.Track(resourcelifecycle.DeviceScope(), name, order, func(ctx context.Context, _ resourcelifecycle.Scope) error {
		if r.hold != nil {
			if err := r.hold(name); err != nil {
				return err
			}
		}
		return cleanup(ctx)
	})
}

// trackReads cancels background reads early and joins them after the sweeps, just before the
// store closes. A read stuck in the filesystem cannot be cancelled. Once its context has ended it
// starts no program and no transaction, so it holds back only what protects running work.
func (r *runtimeResources) trackReads(name string, reads interface {
	Stop()
	Close(context.Context) error
}) {
	r.Track(name, 22, func(context.Context) error { reads.Stop(); return nil })
	r.Track(name+"-join", 127, reads.Close)
}

func (r *runtimeResources) setMCP(registry *mcp.Runtime) {
	r.mcpRegistry = registry
	r.Track("mcp", 110, func(ctx context.Context) error { return registry.Close(ctx) })
}

func (r *runtimeResources) setCLISocket(server *clisocket.Server) {
	if r == nil || server == nil {
		return
	}
	r.cliSocket = server
	r.Track("cli-socket", 10, func(context.Context) error { return server.Close() })
}

func (r *runtimeResources) setHTTPServer(server *http.Server) {
	if r == nil || server == nil {
		return
	}
	r.httpServer = server
	r.Track("http-server", 20, endOfServer(server))
}

func (r *runtimeResources) setProfileServer(server *http.Server, listener net.Listener) {
	if r == nil || server == nil || listener == nil {
		return
	}
	r.profileServer = server
	r.Track("profile-server", 15, endOfServer(server))
}

// endOfServer returns the end of server. It waits for the active requests and, when its time ends
// first, cancels them and closes their connections. A closed connection does not end its handler, so
// the handlers are counted.
func endOfServer(server *http.Server) func(context.Context) error {
	var active workscope.Group
	handler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, finish, err := active.Begin(r.Context())
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer finish()
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	return func(ctx context.Context) error {
		err := server.Shutdown(ctx)
		if ctx.Err() != nil {
			err = server.Close()
		}
		active.Stop()
		return errors.Join(err, active.Wait(ctx))
	}
}

func (r *runtimeResources) SetDB(database *db.Store) {
	if r == nil || database == nil {
		return
	}
	r.db = database
	r.Track("database", 130, database.Shutdown)
}

// Release ends everything within resourceReleaseTimeout and the store's floor, for a quit and for
// a start that did not finish.
func (r *runtimeResources) Release(parent context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), resourceReleaseTimeout)
	defer cancel()
	return r.Close(ctx)
}

// Close releases every resource, within ctx and the store's floor.
func (r *runtimeResources) Close(ctx context.Context) error {
	if r == nil || r.lifecycle == nil {
		return nil
	}
	return r.lifecycle.Shutdown(ctx, resourcelifecycle.DeviceScope(), resourcelifecycle.Shutdown{
		Users: resourceUsers,
		Reserve: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.WithoutCancel(ctx), db.StoreShutdownFloor)
		},
	})
}

func (r *runtimeResources) performanceGauges() map[string]int64 {
	if r == nil || r.db == nil {
		return nil
	}
	stats := r.db.Stats()
	analysis := fileoutline.ProcessCacheStats()
	gauges := map[string]int64{
		"db_reader_open":            int64(stats.Reader.OpenConnections),
		"db_reader_in_use":          int64(stats.Reader.InUse),
		"db_reader_idle":            int64(stats.Reader.Idle),
		"db_reader_wait_count":      stats.Reader.WaitCount,
		"db_reader_wait_ns":         stats.Reader.WaitDuration.Nanoseconds(),
		"db_writer_open":            int64(stats.Writer.OpenConnections),
		"db_writer_in_use":          int64(stats.Writer.InUse),
		"db_writer_wait_count":      stats.Writer.WaitCount,
		"db_writer_wait_ns":         stats.Writer.WaitDuration.Nanoseconds(),
		"source_analysis_entries":   int64(analysis.Entries),
		"source_analysis_bytes":     analysis.Bytes,
		"source_analysis_hits":      analysis.Hits,
		"source_analysis_misses":    analysis.Misses,
		"source_analysis_joins":     analysis.Joins,
		"source_analysis_evictions": analysis.Evictions,
		"source_analysis_bypasses":  analysis.Bypasses,
	}
	for name, value := range db.ProcessWork().Counters() {
		gauges["store_"+name] = value
	}
	for name, value := range r.db.MaintenanceWork() {
		gauges["store_"+name] = value
	}
	return gauges
}
