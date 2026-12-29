package bgprocess_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestProjectBackgroundWireFixtureMatchesRegistry verifies that the shared Go->Den
// wire fixture matches the exact JSON emitted by bgprocess.Registry when a background
// job starts (omitting `process`) and when its last listening port closes (omitting `ports`).
func TestProjectBackgroundWireFixtureMatchesRegistry(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "..", "lycaon-den", "src", "project", "project-background-wire-events.fixture.json")
	rawFixture, err := os.ReadFile(fixturePath)
	testutil.FailErr(t, "read shared wire fixture", err)

	var fixture map[string]map[string]any
	testutil.FailErr(t, "unmarshal shared wire fixture", json.Unmarshal(rawFixture, &fixture))

	var (
		portMu    sync.Mutex
		mockPorts = map[string][]netip.AddrPort{}
		eventMu   sync.Mutex
		events    []api.ProjectBackgroundEvent
		eventCh   = make(chan api.ProjectBackgroundEvent, 16)
	)

	reg := newTestRegistry(t, bgprocess.Config{
		MaxBackground:        4,
		SweepInterval:        time.Hour,
		OutputCoalesceWindow: 40 * time.Millisecond,
		ListenerObserver: func(_ context.Context) ([]bgprocess.ObservedListener, error) {
			portMu.Lock()
			defer portMu.Unlock()
			var out []bgprocess.ObservedListener
			for handle, addrs := range mockPorts {
				for _, addr := range addrs {
					out = append(out, bgprocess.ObservedListener{
						Addr:   addr,
						Handle: handle,
					})
				}
			}
			return out, nil
		},
	}, bgprocess.Hooks{
		PublishProject: func(_ context.Context, ev api.ProjectBackgroundEvent) {
			eventMu.Lock()
			events = append(events, ev)
			eventMu.Unlock()
			select {
			case eventCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })

	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	handle, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1",
		ProjectID: "proj-1",
		Runner:    runner,
		Mode:      bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("wire fixture server"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start background pipeline", err)

	awaitEvent := func(wantAction string) api.ProjectBackgroundEvent {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case ev := <-eventCh:
				if ev.Action == wantAction {
					return ev
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for %q event", wantAction)
			}
		}
	}

	startedEv := awaitEvent("started")

	portMu.Lock()
	mockPorts[handle] = []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:4321")}
	portMu.Unlock()
	reg.RefreshListeners(t.Context())
	portAddedEv := awaitEvent("ports_changed")

	portMu.Lock()
	delete(mockPorts, handle)
	portMu.Unlock()
	reg.RefreshListeners(t.Context())
	portRemovedEv := awaitEvent("ports_changed")

	_, err = reg.Lifecycle.StopProjectProcess("proj-1", handle, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop background pipeline", err)
	_, err = reg.Lifecycle.Await(t.Context(), "sess-1", handle, 5*time.Second)
	testutil.FailErr(t, "await background pipeline stop", err)

	normalize := func(ev api.ProjectBackgroundEvent) map[string]any {
		t.Helper()
		ev.ProcessID = "bg-wire-1"
		b, mErr := json.Marshal(ev)
		testutil.FailErr(t, "marshal emitted event", mErr)
		var out map[string]any
		testutil.FailErr(t, "unmarshal emitted event", json.Unmarshal(b, &out))
		return out
	}

	cases := []struct {
		key string
		ev  api.ProjectBackgroundEvent
	}{
		{"started_omits_process", startedEv},
		{"ports_changed_with_port", portAddedEv},
		{"ports_changed_last_port_removed", portRemovedEv},
	}

	for _, tc := range cases {
		got := normalize(tc.ev)
		want := fixture[tc.key]
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("wire fixture %q mismatch:\n got: %s\nwant: %s", tc.key, gotJSON, wantJSON)
		}
	}

	if _, hasProcess := normalize(startedEv)["process"]; hasProcess {
		t.Fatal("started wire event unexpectedly included process field")
	}
	if _, hasPorts := normalize(portRemovedEv)["ports"]; hasPorts {
		t.Fatal("last-port-removed wire event unexpectedly included ports field")
	}
}
