package endpointprobe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

var waiting = Reader{SessionID: "s", OwnerID: "s", ProjectID: "p"}

type service struct {
	url      string
	port     uint16
	status   atomic.Int64
	requests atomic.Int64
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{}
	s.status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.requests.Add(1)
		w.WriteHeader(int(s.status.Load()))
	}))
	t.Cleanup(server.Close)
	s.url, s.port = server.URL+"/health", netip.MustParseAddrPort(server.Listener.Addr().String()).Port()
	return s
}

// newProber returns a prober whose every change arrives on the channel.
func newProber(t *testing.T, config Config) (*Prober, <-chan struct{}) {
	t.Helper()
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		return true
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil) })
	changes := make(chan struct{}, 64)
	if config.Screen == nil {
		config.Screen = func(_ context.Context, text string) (string, error) { return text, nil }
	}
	config.Changed = func(string, string) { changes <- struct{}{} }
	p := New()
	p.Configure(config)
	t.Cleanup(func() { p.Release(func(string) bool { return false }) })
	return p, changes
}

func named(target string, more ...string) recordrelations.Request {
	equal := map[string]any{"target": target}
	for i := 0; i < len(more); i += 2 {
		equal[more[i]] = more[i+1]
	}
	return recordrelations.Request{Equal: equal}
}

func (p *Prober) look(ctx context.Context, watchID string, reader Reader, req recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
	ctx, end := p.Begin(ctx, watchID, reader)
	rows, gaps, err := p.Rows(ctx, reader.SessionID, req)
	return rows, gaps, end(err)
}

func approved(port uint16) Reader {
	reader := waiting
	reader.Approved = Ports{Listed: []uint16{port}}
	return reader
}

// Only a watch sends a probe, and the last watch to end stops them.
func TestOnlyAWatchProbes(t *testing.T) {
	s := newService(t)
	p, changes := newProber(t, Config{})
	for _, watchID := range []string{"", "w"} {
		if watchID == "w" {
			rows, gaps, err := p.look(t.Context(), watchID, approved(s.port), named(s.url))
			testutil.FailErr(t, "first look", err)
			if len(rows) != 0 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonUnobserved {
				t.Fatalf("before the first answer: rows %v, gaps %v", rows, gaps)
			}
			<-changes
		} else if _, gaps, err := p.look(t.Context(), watchID, approved(s.port), named(s.url)); err != nil || len(gaps) != 1 || s.requests.Load() != 0 {
			t.Fatalf("a read without a watch: gaps %v, error %v, %d requests", gaps, err, s.requests.Load())
		}
	}
	for _, spelling := range []string{s.url, strings.Replace(s.url, "http://", "HTTP://", 1)} {
		rows, gaps, err := p.look(t.Context(), "w", approved(s.port), named(spelling))
		testutil.FailErr(t, "look", err)
		if len(rows) != 1 || len(gaps) != 0 || rows[0].Target != spelling || rows[0].Ready != 1 || rows[0].Status == nil || *rows[0].Status != http.StatusOK {
			t.Fatalf("%s: rows %+v, gaps %v", spelling, rows, gaps)
		}
	}
	if rows, _, err := p.Rows(t.Context(), "another", named(s.url)); err != nil || len(rows) != 0 {
		t.Fatalf("another session reads %v, error %v", rows, err)
	}
	s.status.Store(http.StatusServiceUnavailable)
	<-changes
	rows, _, err := p.look(t.Context(), "w", approved(s.port), named(s.url))
	if err != nil || len(rows) != 1 || rows[0].Ready != 0 || *rows[0].Status != http.StatusServiceUnavailable {
		t.Fatalf("after the service failed: %+v, error %v", rows, err)
	}
	p.Release(func(string) bool { return false })
	if rows, gaps, err := p.Rows(t.Context(), "s", named(s.url)); err != nil || len(rows) != 0 || len(gaps) != 1 {
		t.Fatalf("after the last watch: rows %v, gaps %v, error %v", rows, gaps, err)
	}
}

func TestAWatchProbesOnlyWhatItsReaderMayReach(t *testing.T) {
	s := newService(t)
	tcp := strings.TrimSuffix(strings.TrimPrefix(s.url, "http://"), "/health")
	holder := func(h Holder) func(context.Context, Reader, uint16) Holder {
		return func(context.Context, Reader, uint16) Holder { return h }
	}
	granted := func(ports Ports) func(Reader) Ports { return func(Reader) Ports { return ports } }
	for name, tc := range map[string]struct {
		config Config
		reader Reader
		ready  int64
		code   policycode.Code
	}{
		"approved for the call":  {reader: approved(s.port), ready: 1},
		"approved for another":   {reader: approved(s.port + 1), code: policycode.SandboxTryLoopbackConnect},
		"granted to the chat":    {reader: waiting, config: Config{Granted: granted(Ports{All: true})}, ready: 1},
		"granted another port":   {reader: waiting, config: Config{Granted: granted(Ports{Listed: []uint16{s.port + 1}})}, code: policycode.SandboxTryLoopbackConnect},
		"its own listener":       {reader: waiting, config: Config{Holder: holder(HeldByReader)}, ready: 1},
		"nobody listens":         {reader: waiting, config: Config{Holder: holder(HeldByNobody)}},
		"another program's port": {reader: waiting, config: Config{Holder: holder(HeldByOther)}, code: policycode.SandboxTryLoopbackConnect},
	} {
		for _, request := range []recordrelations.Request{named(s.url, "method", "HEAD"), named(tcp, "protocol", "tcp")} {
			p, changes := newProber(t, tc.config)
			before := s.requests.Load()
			_, _, err := p.look(t.Context(), "w", tc.reader, request)
			if !tc.code.IsZero() {
				if rejected := toolrejection.AsToolReject(err); rejected == nil || rejected.Code != tc.code || s.requests.Load() != before {
					t.Errorf("%s, %v: error %v after %d requests", name, request.Equal, err, s.requests.Load()-before)
				}
				continue
			}
			testutil.FailErr(t, name, err)
			<-changes
			rows, _, err := p.look(t.Context(), "w", tc.reader, request)
			if err != nil || len(rows) != 1 || rows[0].Ready != tc.ready {
				t.Errorf("%s, %v: rows %+v, error %v", name, request.Equal, rows, err)
			}
			if tc.ready == 0 && s.requests.Load() != before {
				t.Errorf("%s: a request was sent", name)
			}
		}
	}
}

// A permission that is taken back ends the watch at its next look.
func TestAWithdrawnPermissionEndsTheWatch(t *testing.T) {
	s := newService(t)
	var withdrawn atomic.Bool
	p, changes := newProber(t, Config{Granted: func(Reader) Ports { return Ports{All: !withdrawn.Load()} }})
	_, _, err := p.look(t.Context(), "w", waiting, named(s.url))
	testutil.FailErr(t, "first look", err)
	<-changes
	withdrawn.Store(true)
	<-changes
	if _, _, err := p.look(t.Context(), "w", waiting, named(s.url)); toolrejection.AsToolReject(err) == nil {
		t.Fatalf("after the grant ended: %v", err)
	}
}

func TestAWatchRefusesAnEndpointItCannotAsk(t *testing.T) {
	p, _ := newProber(t, Config{Screen: func(_ context.Context, text string) (string, error) {
		return strings.ReplaceAll(text, "hidden", "[redacted]"), nil
	}})
	for _, request := range []recordrelations.Request{
		named("localhost"), named("localhost:0"), named("10.0.0.1:5432"), named("ftp://localhost/"), named("http://user:word@localhost/"),
		named("http://localhost:1/", "method", "POST"), named("http://localhost:1/", "protocol", "tcp"), named("localhost:1", "protocol", "http"),
		named("localhost:1", "method", "GET"), named("http://localhost:1/?key=hidden"),
	} {
		if _, _, err := p.look(t.Context(), "w", approved(1), request); toolrejection.AsToolReject(err) == nil {
			t.Errorf("%v: %v", request.Equal, err)
		}
	}
	if _, _, err := p.look(t.Context(), "w", waiting, recordrelations.Request{}); err == nil {
		t.Error("a watch that names no target was admitted")
	}
	if len(p.running) != 0 {
		t.Errorf("%d series started", len(p.running))
	}
}
