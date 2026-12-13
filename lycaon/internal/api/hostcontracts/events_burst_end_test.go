package hostcontracts

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A reader that holds a read's tail until more bytes arrive gets an event without waiting for the heartbeat.
func TestEventStreamEndsBurstWithComment(t *testing.T) {
	sessionFixture := storetest.New(t)
	hub := events.NewMemoryHub()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projecttest.CreateWithRoot(t.Context(), reg, t.TempDir())
	testutil.FailErr(t, "project.CreateWithRoot failed", err)

	sessionStore := sessionFixture
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{
		Store: sessionStore, Projects: reg, Sessions: session.NewHost(sessionStore, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)}, Host: hostapi.HostDependencies{Events: hub, EventHeartbeatInterval: time.Hour}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	testutil.FailErr(t, "net.Listen failed", err)
	httpServer := &http.Server{Handler: srv}
	go func() { _ = httpServer.Serve(ln) }()
	defer httpServer.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://%s/v1/events?project_id=%s", ln.Addr().String(), p.ID), nil)
	testutil.FailErr(t, "http.NewRequestWithContext failed", err)
	req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
	resp, err := http.DefaultClient.Do(req)
	testutil.FailErr(t, "http.DefaultClient.Do failed", err)
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	testutil.FailErr(t, "read stream preamble failed", err)
	if !strings.Contains(line, "connected") {
		t.Fatalf("stream preamble = %q, want a connected comment", line)
	}
	testutil.FailErr(t, "publish session event failed", hub.Publish(t.Context(), api.EventTopicSession, events.PublishKey{Project: p.ID, EntityRevision: 1}, api.SessionEvent{
		ID: "session-1", ProjectID: p.ID, Action: api.SessionEventActionUpdated, Status: api.SessionStatusIdle,
	}))

	var lines []string
	sawEvent := false
	for {
		line, err := reader.ReadString('\n')
		testutil.FailErr(t, "read stream failed", err)
		lines = append(lines, line)
		switch {
		case strings.HasPrefix(line, "data:"):
			sawEvent = true
		case line == strings.SplitAfter(events.BurstEndComment, "\n")[0]:
			if !sawEvent {
				t.Fatalf("the stream ended a burst before writing an event: %q", lines)
			}
			return
		}
	}
}
