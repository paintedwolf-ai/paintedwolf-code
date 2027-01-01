package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/clisocket"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
)

type runtimeResources struct {
	lifecycle *resourcelifecycle.Registry
	// closeCtx closes a resource whose registration failed, even after startup is canceled.
	closeCtx context.Context
	mu       sync.Mutex
	trackErr error

	cliSocket     *clisocket.Server
	httpServer    *http.Server
	profileServer *http.Server
	mcpRegistry   *mcp.Runtime
	db            *db.Store
}

func newRuntimeResources(ctx context.Context) *runtimeResources {
	resources := &runtimeResources{lifecycle: resourcelifecycle.New(), closeCtx: context.WithoutCancel(ctx)}
	releaseWatchers := repochange.AcquireWatcherLifetime()
	resources.TrackInput("source-watchers", 85, releaseWatchers)
	resources.Track("debug-captures", 150, func(context.Context) error { observability.CloseDebugCaptures(); return nil })
	return resources
}

func (r *runtimeResources) Track(name string, order int, cleanup func(context.Context) error) {
	r.track(name, order, cleanup)
}

// TrackInput tracks an observer or a watch of something outside this engine.
// disconnect releases it even when the engine cannot close.
func (r *runtimeResources) TrackInput(name string, order int, cleanup func(context.Context) error) {
	if r != nil && r.lifecycle != nil {
		r.trackWith(r.lifecycle.TrackInput, name, order, cleanup)
	}
}

func (r *runtimeResources) track(name string, order int, cleanup func(context.Context) error) bool {
	return r != nil && r.lifecycle != nil && r.trackWith(r.lifecycle.Track, name, order, cleanup)
}

func (r *runtimeResources) trackWith(track func(resourcelifecycle.Scope, string, int, resourcelifecycle.Cleanup) error, name string, order int, cleanup func(context.Context) error) bool {
	if cleanup == nil {
		return false
	}
	if err := track(resourcelifecycle.DeviceScope(), name, order, func(ctx context.Context, _ resourcelifecycle.Scope) error {
		return cleanup(ctx)
	}); err != nil {
		slog.Error("register runtime resource cleanup failed", "resource", name, "error", err)
		if closeErr := cleanup(r.closeCtx); closeErr != nil {
			slog.Error("close unregistered runtime resource failed", "resource", name, "error", closeErr)
			err = errors.Join(err, closeErr)
		}
		r.mu.Lock()
		r.trackErr = errors.Join(r.trackErr, err)
		r.mu.Unlock()
		return false
	}
	return true
}

func (r *runtimeResources) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trackErr
}

func (r *runtimeResources) setMCP(registry *mcp.Runtime) {
	if r == nil || registry == nil {
		return
	}
	if !r.track("mcp", 110, func(ctx context.Context) error { return registry.Close(ctx) }) {
		return
	}
	r.mcpRegistry = registry
}

func (r *runtimeResources) setCLISocket(server *clisocket.Server) bool {
	if r == nil || server == nil {
		return false
	}
	if !r.track("cli-socket", 10, func(context.Context) error { return server.Close() }) {
		return false
	}
	r.cliSocket = server
	return true
}

func (r *runtimeResources) setHTTPServer(server *http.Server) bool {
	if r == nil || server == nil {
		return false
	}
	if !r.track("http-server", 20, func(ctx context.Context) error {
		shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := server.Shutdown(shutdownCtx)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}) {
		return false
	}
	r.httpServer = server
	return true
}

func (r *runtimeResources) setProfileServer(server *http.Server, listener net.Listener) {
	if r == nil || server == nil || listener == nil {
		return
	}
	if !r.track("profile-server", 15, func(ctx context.Context) error {
		shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := server.Shutdown(shutdownCtx)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}) {
		return
	}
	r.profileServer = server
}

func (r *runtimeResources) SetDB(database *db.Store) {
	if r == nil || database == nil {
		return
	}
	if !r.track("database", 130, database.Shutdown) {
		return
	}
	r.db = database
}

func (r *runtimeResources) Close(ctx context.Context) error {
	if r == nil || r.lifecycle == nil {
		return nil
	}
	return r.lifecycle.Dispose(ctx, resourcelifecycle.DeviceScope())
}

// disconnect releases the observers and watches that still bring this engine
// events from outside, and nothing that its remaining work may need.
func (r *runtimeResources) disconnect(ctx context.Context) error {
	if r == nil || r.lifecycle == nil {
		return nil
	}
	return r.lifecycle.Disconnect(ctx, resourcelifecycle.DeviceScope())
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
	for table, held := range db.LongHolds() {
		gauges["db_writer_long_hold_ns."+table] = held.Nanoseconds()
	}
	for name, value := range r.db.MaintenanceWork() {
		gauges["store_"+name] = value
	}
	return gauges
}
