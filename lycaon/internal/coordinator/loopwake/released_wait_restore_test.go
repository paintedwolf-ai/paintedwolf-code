package loopwake

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// releasedWait is a wait_leases row as released builds stored it.
type releasedWait struct {
	name          string
	status        string
	deadline      time.Duration // zero stores no deadline
	untilComplete bool
	conditions    string
	ports         string
	winner        string
	// end is what satisfies the wait after the restart. A wait without one
	// ends on its own.
	end func(t *testing.T, loop *LoopEngine, host *restoredHost, sessionID string)
	// kind is the condition the session is resumed with.
	kind string
}

// restoredHost holds the host facts a restored wait is evaluated against.
type restoredHost struct {
	mu        sync.Mutex
	idle      map[string]bool
	overlay   map[string]bool
	delivered map[string][]string
	// owed holds the results of the latest host.
	owed *owedLedger
}

func (h *restoredHost) set(facts map[string]bool, sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	facts[sessionID] = true
}

func (h *restoredHost) read(facts map[string]bool, sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return facts[sessionID]
}

func (h *restoredHost) record(sessionID, kind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delivered[sessionID] = append(h.delivered[sessionID], kind)
}

func (h *restoredHost) deliveries(sessionID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.delivered[sessionID]...)
}

func workerFinished(t *testing.T, loop *LoopEngine, host *restoredHost, sessionID string) {
	t.Helper()
	host.owed.finish(t, loop, sessionID, finishedWorker("job-1"))
}

func releasedWaits(httpURL string, httpPort, port int) []releasedWait {
	const later = 10 * time.Minute
	return []releasedWait{
		{name: "next worker", status: "armed", deadline: later, conditions: `[{"kind":"next_worker_done"}]`, end: workerFinished, kind: "next_worker_done"},
		{name: "all workers idle", status: "armed", deadline: later, conditions: `[{"kind":"all_workers_idle"}]`, kind: "all_workers_idle",
			end: func(t *testing.T, loop *LoopEngine, host *restoredHost, sessionID string) {
				host.set(host.idle, sessionID)
				workerFinished(t, loop, host, sessionID)
			}},
		{name: "overlay to promote", status: "armed", deadline: later, conditions: `[{"kind":"overlay_promote_pending"}]`, kind: "overlay_promote_pending",
			end: func(t *testing.T, loop *LoopEngine, host *restoredHost, sessionID string) {
				host.set(host.overlay, sessionID)
				workerFinished(t, loop, host, sessionID)
			}},
		{name: "scan", status: "armed", deadline: later, conditions: `[{"kind":"scan_done"}]`, kind: "scan_done",
			end: func(t *testing.T, loop *LoopEngine, host *restoredHost, sessionID string) {
				host.owed.finish(t, loop, sessionID, finishedScan("scan-1"))
			}},
		{name: "command lost with its host", status: "armed", deadline: later, untilComplete: true,
			conditions: `[{"kind":"process_done","handles":["command-1"]}]`, kind: "process_done"},
		{name: "command without a deadline", status: "armed", untilComplete: true,
			conditions: `[{"kind":"process_done","handles":["command-1"]}]`, kind: "process_done"},
		{name: "server", status: "armed", deadline: later, ports: fmt.Sprintf("[%d]", httpPort), kind: "http_ready",
			conditions: fmt.Sprintf(`[{"kind":"http_ready","url":%q,"method":"GET","status_min":200,"status_max":299}]`, httpURL)},
		{name: "port", status: "armed", deadline: later, ports: fmt.Sprintf("[%d]", port), kind: "port_ready",
			conditions: fmt.Sprintf(`[{"kind":"port_ready","host":"127.0.0.1","port":%d}]`, port)},
		// Released builds stored a wait without conditions or ports as null.
		{name: "deadline passed while down", status: "armed", deadline: -time.Minute, conditions: "null", ports: "null", kind: "timer"},
		{name: "ended but not told", status: "resolved", deadline: later, conditions: `[{"kind":"process_done","handles":["command-1"]}]`,
			winner: `{"kind":"process_done","outcome":"succeeded","handles":["command-1"],"report":"exit 0"}`, kind: "process_done"},
		{name: "timed out but not told", status: "timed_out", deadline: -time.Minute, conditions: "null", kind: "timer"},
	}
}

func seedReleasedWaits(t *testing.T, path string, waits []releasedWait) {
	t.Helper()
	conn, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339Nano)
	for i, w := range waits {
		id := releasedSession(i)
		_, err := conn.ExecContext(t.Context(), `
			INSERT INTO sessions (id, project_id, owner_person_id, posture, title, created_at, updated_at, activity_at)
			SELECT ?, project_id, owner_person_id, posture, 'released wait', ?, ?, ? FROM sessions LIMIT 1`, id, stamp, stamp, stamp)
		testutil.FailErr(t, "seed session for "+w.name, err)
		var deadline, resolved any
		if w.deadline != 0 {
			deadline = now.Add(w.deadline).Format(time.RFC3339Nano)
		}
		if w.status != "armed" {
			resolved = stamp
		}
		ports := w.ports
		if ports == "" {
			ports = "null"
		}
		_, err = conn.ExecContext(t.Context(), `INSERT INTO wait_leases
			(id, session_id, root_session_id, project_id, project_dir, tool_call_id, worker_job_id, profile_id, status, deadline_at,
			 until_complete, conditions_json, loopback_ports_json, winner_json, reason, created_at, updated_at, resolved_at)
			SELECT 'lease-' || id, id, id, project_id, '', 'call-1', NULL, 'coordinator', ?, ?, ?, ?, ?, NULLIF(?, ''), 'waiting', ?, ?, ?
			FROM sessions WHERE id = ?`,
			w.status, deadline, w.untilComplete, w.conditions, ports, w.winner, stamp, stamp, resolved, id)
		testutil.FailErr(t, "seed lease for "+w.name, err)
	}
	testutil.FailErr(t, "close released store", conn.Close())
}

func releasedSession(i int) string { return fmt.Sprintf("released-wait-%d", i) }

// restartOn runs a new host over the store and recovers its waits.
func restartOn(t *testing.T, store *awaitstore.Store, host *restoredHost, sessions int) *LoopEngine {
	t.Helper()
	loop := NewLoopEngine()
	loop.Subscriptions.SetWaitStore(store)
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
	}
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	deps.ParentWorkerReading = func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
		if host.read(host.idle, sess.ID) {
			return idleParentReading(ctx, sess)
		}
		return busyParentReading(ctx, sess)
	}
	deps.HostWakeOverlayPromoteDue = func(_ context.Context, id string) (bool, error) { return host.read(host.overlay, id), nil }
	deps.ScanCycleOpen = func(context.Context, string) bool { return true }
	deps.ProcessState = func(string, string) (bool, bool) { return false, false }
	deps.RunWaitResume = func(_ context.Context, id string, delivery WaitDelivery) (*promptresult.Result, error) {
		host.record(id, delivery.Condition.Kind)
		return &promptresult.Result{}, delivery.Admitted()
	}
	deps.RunPrompt = func(_ context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
		host.record(in.SessionID, "prompt:"+string(in.Wake))
		return &promptresult.Result{}, nil
	}
	host.owed = trackOwed(&deps)
	loop.SetDeps(deps)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		for i := range sessions {
			loop.ForgetSession(context.Background(), releasedSession(i))
		}
	})
	testutil.FailErr(t, "recover waits", RecoverWaitLeases(ctx, loop.Subscriptions, store))
	return loop
}

// Every wait a released build could leave behind is restored after an upgrade,
// ends on its own condition, and resumes its session once.
func TestReleasedWaitsResumeOnceAfterUpgrade(t *testing.T) {
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		return true
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(server.Close)
	httpPort := server.Listener.Addr().(*net.TCPAddr).Port
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	t.Cleanup(func() { _ = listener.Close() })
	waits := releasedWaits(server.URL, httpPort, listener.Addr().(*net.TCPAddr).Port)

	// The first and the latest released schema revisions.
	for _, version := range []string{"1.0.0", "1.0.3-rc1"} {
		t.Run(version, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", version, "store.db"))
			testutil.FailErr(t, "read released store", err)
			path := filepath.Join(t.TempDir(), "store.db")
			testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
			seedReleasedWaits(t, path, waits)
			testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))
			database := testdbfixture.OpenPath(t, path)

			store := &awaitstore.Store{DB: database}
			host := &restoredHost{idle: map[string]bool{}, overlay: map[string]bool{}, delivered: map[string][]string{}}
			loop := restartOn(t, store, host, len(waits))
			for i, w := range waits {
				id := releasedSession(i)
				if w.end != nil {
					if got := host.deliveries(id); len(got) != 0 || !loop.Waits.IsSleeping(id) {
						t.Fatalf("%s: delivered %v and sleeping %v before its condition held", w.name, got, loop.Waits.IsSleeping(id))
					}
					w.end(t, loop, host, id)
				}
				testutil.WaitFor(t, w.name+" resumes its session", func() bool { return len(host.deliveries(id)) > 0 })
			}
			loop.Turns.WaitForAsyncTurns(t.Context())

			again := restartOn(t, store, host, len(waits))
			again.Turns.WaitForAsyncTurns(t.Context())
			for i, w := range waits {
				if got := host.deliveries(releasedSession(i)); len(got) != 1 || got[0] != w.kind {
					t.Errorf("%s: resumed with %v, want once with %s", w.name, got, w.kind)
				}
			}
			active, err := store.Active(t.Context())
			testutil.FailErr(t, "read armed waits", err)
			if len(active) != 0 {
				t.Errorf("waits still armed: %+v", active)
			}
		})
	}
}
