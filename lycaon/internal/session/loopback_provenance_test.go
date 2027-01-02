package session

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// provenanceFixture is a host whose socket table, launch lineage, and
// container engine the test states outright.
type provenanceFixture struct {
	atStart        []socketListener
	startErr       error
	now            []socketListener
	nowErr         error
	withheld       bool
	sessions       map[int]string
	processNames   map[int]string
	meta           map[string]holderSessionMeta
	containers     []dockerContainerInfo
	nativeObserver nativeListenerObserver
}

func (f *provenanceFixture) resolver(ctx context.Context) *DefaultLoopbackProvenance {
	started := false
	p := newLoopbackProvenance(
		ctx,
		func(context.Context) (listenerView, error) {
			if !started {
				started = true
				return listenerView{listeners: f.atStart, complete: !f.withheld}, f.startErr
			}
			return listenerView{listeners: f.now, complete: !f.withheld}, f.nowErr
		},
		func(pid int) (string, bool) {
			s, ok := f.sessions[pid]
			return s, ok
		},
		func(context.Context) []dockerContainerInfo { return f.containers },
		f.nativeObserver,
	)
	p.processName = func(pid int) (string, bool) {
		if f.processNames == nil {
			return "", false
		}
		name, ok := f.processNames[pid]
		return name, ok
	}
	if f.meta != nil {
		p.metaOverride = func(_ context.Context, sessionID, _, _ string) (holderSessionMeta, bool) {
			m, ok := f.meta[sessionID]
			return m, ok
		}
	}
	p.SetHostSources(brokerChats{}, nil, nil)
	return p
}

func listenerAt(pid int, addr string) socketListener {
	ap := netip.MustParseAddrPort(addr)
	return socketListener{PID: pid, Port: ap.Port(), Addr: ap.Addr()}
}

func listenerV6At(pid int, addr string, ipv6Only bool) socketListener {
	ap := netip.MustParseAddrPort(addr)
	return socketListener{PID: pid, Port: ap.Port(), Addr: ap.Addr(), IPv6Only: ipv6Only}
}

type partialListenerChats struct {
	brokerChats
	unread string
}

func (c partialListenerChats) Get(ctx context.Context, id string) (*api.Session, error) {
	if id == c.unread {
		return nil, errors.New("session unavailable")
	}
	return c.brokerChats.Get(ctx, id)
}

func TestLoopbackOwnershipByLaunchLineage(t *testing.T) {
	ctx := context.Background()
	f := &provenanceFixture{
		now:      []socketListener{listenerAt(4242, "127.0.0.1:9999")},
		sessions: map[int]string{4242: "chat-1"},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(ctx, "chat-1", "/workspace", 9999)
	if !owned || evidence.Method != ProvenanceLineage {
		t.Fatalf("listener launched by this session: owned=%v evidence=%+v", owned, evidence)
	}
	if len(evidence.Holders) != 1 || evidence.Holders[0].Kind != api.LoopbackHolderKindThisSession {
		t.Fatalf("expected api.LoopbackHolderKindThisSession, got %+v", evidence.Holders)
	}
	f.sessions[4242] = "nested"
	resolver := f.resolver(t.Context())
	chats := brokerChats{worker: &api.Session{ID: "nested", ParentSessionID: "worker", RootSessionID: "chat-1"}}
	for _, unread := range []string{"nested", "chat-2"} {
		resolver.SetHostSources(partialListenerChats{chats, unread}, nil, nil)
		owned, evidence = resolver.IsSessionOwned(ctx, "chat-2", "/workspace", 9999)
		if owned || evidence.Method != ProvenanceUnverified || len(evidence.Holders) != 1 ||
			evidence.Holders[0].Kind != api.LoopbackHolderKindUnknown || evidence.Holders[0].SessionID != "" {
			t.Fatalf("unread %s: owned=%v evidence=%+v", unread, owned, evidence)
		}
	}
	resolver.SetHostSources(partialListenerChats{chats, "chat-1"}, nil, nil)
	owned, evidence = resolver.IsSessionOwned(ctx, "chat-1", "/workspace", 9999)
	if !owned || evidence.Method != ProvenanceLineage {
		t.Fatalf("launcher's root establishes ownership: owned=%v evidence=%+v", owned, evidence)
	}
	resolver.SetHostSources(chats, nil, nil)
	owned, evidence = resolver.IsSessionOwned(ctx, "chat-1", "/workspace", 9999)
	if !owned || evidence.Method != ProvenanceLineage {
		t.Fatalf("worker in this chat: owned=%v evidence=%+v", owned, evidence)
	}
	owned, evidence = resolver.IsSessionOwned(ctx, "chat-2", "/workspace", 9999)
	if owned || evidence.Method != ProvenanceOtherSession {
		t.Fatalf("another session's listener: owned=%v evidence=%+v", owned, evidence)
	}
	if len(evidence.Holders) != 1 || evidence.Holders[0].Kind != api.LoopbackHolderKindOtherSession || evidence.Holders[0].SessionID != "chat-1" {
		t.Fatalf("expected api.LoopbackHolderKindOtherSession for chat-1, got %+v", evidence.Holders)
	}
}

func TestLoopbackOwnershipRefusesExposedChatListener(t *testing.T) {
	for _, addr := range []string{"[::]:9999", "0.0.0.0:9999", "192.168.1.20:9999"} {
		f := &provenanceFixture{
			now:      []socketListener{listenerAt(4242, addr)},
			sessions: map[int]string{4242: "chat-1"},
		}
		owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", "/workspace", 9999)
		if owned || evidence.Method != ProvenanceExposed {
			t.Errorf("chat listener on %s: owned=%v evidence=%+v, want external exposure", addr, owned, evidence)
		}
	}
}

// A port that appears during the session is not the chat's merely because it
// is new: a service the person starts, or another session's, stays foreign.
func TestLoopbackOwnershipIgnoresListenersThatMerelyAppeared(t *testing.T) {
	f := &provenanceFixture{
		now:          []socketListener{listenerAt(777, "127.0.0.1:5173")},
		processNames: map[int]string{777: "node"},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", "/workspace", 5173)
	if owned {
		t.Fatalf("a listener outside every chat lineage was owned: %+v", evidence)
	}
	if len(evidence.Holders) != 1 || evidence.Holders[0].Kind != api.LoopbackHolderKindExternalProcess || evidence.Holders[0].ProcessName != "node" {
		t.Fatalf("expected api.LoopbackHolderKindExternalProcess node, got %+v", evidence.Holders)
	}
}

// Every holder must descend from the chat; one foreign holder on the same port
// keeps it foreign.
func TestLoopbackOwnershipNeedsEveryHolder(t *testing.T) {
	workspace := "/workspace/my-app"
	converged := &provenanceFixture{
		now:      []socketListener{listenerAt(4242, "127.0.0.1:9999"), listenerAt(4243, "[::1]:9999")},
		sessions: map[int]string{4242: "chat-1", 4243: "chat-1"},
	}
	if owned, evidence := converged.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 9999); !owned || evidence.Method != ProvenanceLineage {
		t.Fatalf("all-holder session convergence rejected: owned=%v evidence=%+v", owned, evidence)
	}

	f := &provenanceFixture{
		now:        []socketListener{listenerAt(4242, "127.0.0.1:9999"), listenerAt(900, "[::1]:9999")},
		sessions:   map[int]string{4242: "chat-1"},
		containers: []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{PublicPort: 9999, LoopbackOnly: true})},
	}
	if owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 9999); owned {
		t.Fatalf("a port shared with a foreign process was owned: %+v", evidence)
	}
	if !f.resolver(t.Context()).HeldByOther(context.Background(), "chat-1", workspace, 9999) {
		t.Fatal("a port shared with a foreign process reported not held by other")
	}

	incompleteHolder := &provenanceFixture{
		now:        []socketListener{listenerAt(4242, "127.0.0.1:9999"), listenerAt(0, "[::1]:9999")},
		sessions:   map[int]string{4242: "chat-1"},
		containers: []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{PublicPort: 9999, LoopbackOnly: true})},
	}
	if owned, evidence := incompleteHolder.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 9999); owned || evidence.Method != ProvenanceUnverified {
		t.Fatalf("incomplete holder PID observation granted ownership: owned=%v evidence=%+v", owned, evidence)
	}
	if !incompleteHolder.resolver(t.Context()).HeldByOther(context.Background(), "chat-1", workspace, 9999) {
		t.Fatal("incomplete holder PID observation reported not held by other")
	}

	nowUnavailable := &provenanceFixture{
		nowErr:     errors.New("socket table unavailable"),
		containers: []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{PublicPort: 9999, LoopbackOnly: true})},
	}
	if owned, evidence := nowUnavailable.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 9999); owned || evidence.Method != ProvenanceUnverified {
		t.Fatalf("unreadable current listener table granted ownership: owned=%v evidence=%+v", owned, evidence)
	}
}

// A workspace compose file is agent-writable text; it never establishes ownership.
func TestLoopbackOwnershipIgnoresComposeManifests(t *testing.T) {
	workspace := t.TempDir()
	manifest := "services:\n  web:\n    ports:\n      - \"127.0.0.1:3001:80\"\n"
	testutil.FailErr(t, "write compose manifest", os.WriteFile(filepath.Join(workspace, "compose.yaml"), []byte(manifest), 0o600))
	f := &provenanceFixture{now: []socketListener{listenerAt(555, "127.0.0.1:3001")}}
	if owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 3001); owned {
		t.Fatalf("a compose manifest established ownership: %+v", evidence)
	}
}

func workspaceContainer(workspace string, mappings ...containerPortMapping) dockerContainerInfo {
	return dockerContainerInfo{Name: "app-web-1", WorkingDir: workspace, Ports: mappings}
}

func TestLoopbackOwnershipByWorkspaceContainer(t *testing.T) {
	ctx := context.Background()
	workspace := "/workspace/my-app"
	loopback := containerPortMapping{IP: "127.0.0.1", PublicPort: 3000, LoopbackOnly: true}
	wildcard := containerPortMapping{IP: "0.0.0.0", PublicPort: 3000}

	f := &provenanceFixture{
		now:          []socketListener{listenerAt(888, "127.0.0.1:3000")},
		processNames: map[int]string{888: "docker-proxy"},
		containers:   []dockerContainerInfo{workspaceContainer(workspace, loopback)},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(ctx, "chat-1", workspace, 3000)
	if !owned || evidence.Method != ProvenanceContainer || evidence.OwnerID != "app-web-1" {
		t.Fatalf("loopback workspace container: owned=%v evidence=%+v", owned, evidence)
	}
	if len(evidence.Holders) != 1 || evidence.Holders[0].Kind != api.LoopbackHolderKindContainerForwarder {
		t.Fatalf("expected api.LoopbackHolderKindContainerForwarder, got %+v", evidence.Holders)
	}

	f = &provenanceFixture{
		now:          []socketListener{listenerAt(888, "127.0.0.1:3000")},
		processNames: map[int]string{888: "docker-proxy"},
		containers:   []dockerContainerInfo{workspaceContainer(workspace, loopback, wildcard)},
	}
	owned, evidence = f.resolver(t.Context()).IsSessionOwned(ctx, "chat-1", workspace, 3000)
	if owned || evidence.Method != ProvenanceExposed {
		t.Fatalf("container also publishing on every interface: owned=%v evidence=%+v", owned, evidence)
	}

	f = &provenanceFixture{
		now:          []socketListener{listenerAt(888, "127.0.0.1:3000")},
		processNames: map[int]string{888: "docker-proxy"},
		containers:   []dockerContainerInfo{workspaceContainer("/workspace/other", loopback)},
	}
	if owned, _ = f.resolver(t.Context()).IsSessionOwned(ctx, "chat-1", workspace, 3000); owned {
		t.Fatal("another workspace's container was attributed to this one")
	}
}

func TestContainerPublicationWithoutHostListenerAttributesNothing(t *testing.T) {
	workspace := "/workspace/my-app"
	loopback := containerPortMapping{IP: "127.0.0.1", PublicPort: 3000, LoopbackOnly: true}
	f := &provenanceFixture{
		containers: []dockerContainerInfo{workspaceContainer(workspace, loopback)},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 3000)
	if owned {
		t.Fatalf("container publication without host listener attributed ownership: %+v", evidence)
	}
}

func TestContainerPublicationWithUnrelatedHostServerIsNotContainerForwarder(t *testing.T) {
	workspace := "/workspace/my-app"
	loopback := containerPortMapping{IP: "127.0.0.1", PublicPort: 3000, LoopbackOnly: true}
	f := &provenanceFixture{
		now:          []socketListener{listenerAt(777, "127.0.0.1:3000")},
		processNames: map[int]string{777: "python3"},
		containers:   []dockerContainerInfo{workspaceContainer(workspace, loopback)},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 3000)
	if owned {
		t.Fatalf("unrelated host server started after baseline was treated as container forwarder: %+v", evidence)
	}
	if len(evidence.Holders) != 1 || evidence.Holders[0].Kind != api.LoopbackHolderKindExternalProcess {
		t.Fatalf("expected api.LoopbackHolderKindExternalProcess, got %+v", evidence.Holders)
	}
	if !evidence.ContainerMismatch {
		t.Fatalf("expected ContainerMismatch=true, got %+v", evidence)
	}
}

func TestContainerPublicationOnIPv4WithOtherHolderOnIPv6IsNotOwned(t *testing.T) {
	workspace := "/workspace/my-app"
	loopbackV4 := containerPortMapping{IP: "127.0.0.1", PublicPort: 8000, LoopbackOnly: true}

	t.Run("another session on IPv6", func(t *testing.T) {
		f := &provenanceFixture{
			now: []socketListener{
				listenerAt(888, "127.0.0.1:8000"),
				listenerAt(999, "[::1]:8000"),
			},
			sessions:     map[int]string{999: "chat-other"},
			processNames: map[int]string{888: "docker-proxy", 999: "python3"},
			meta: map[string]holderSessionMeta{
				"chat-other": {
					SessionID:     "chat-other",
					RootSessionID: "chat-other",
					SessionTitle:  "Tic Tac Toe Game with AI",
					ProjectID:     "proj-ttt",
					ProjectName:   "Tic-Tac-Toe",
					Handle:        "proc-1",
					Command:       "python3 -m http.server 8000",
					Background:    true,
				},
			},
			containers: []dockerContainerInfo{workspaceContainer(workspace, loopbackV4)},
		}
		owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 8000)
		if owned || evidence.Method != ProvenanceOtherSession {
			t.Fatalf("expected not owned and ProvenanceOtherSession, got owned=%v evidence=%+v", owned, evidence)
		}
		if !evidence.ContainerMismatch {
			t.Fatalf("expected ContainerMismatch=true, got %+v", evidence)
		}
		if len(evidence.Holders) != 2 || evidence.Holders[0].Kind != api.LoopbackHolderKindContainerForwarder || evidence.Holders[1].Kind != api.LoopbackHolderKindOtherSession {
			t.Fatalf("unexpected holders: %+v", evidence.Holders)
		}
		if !strings.Contains(evidence.Description, "Tic Tac Toe Game with AI") || !strings.Contains(evidence.Description, "app-web-1") {
			t.Fatalf("description did not mention both holders: %q", evidence.Description)
		}
	})

	t.Run("external process on IPv6", func(t *testing.T) {
		f := &provenanceFixture{
			now: []socketListener{
				listenerAt(888, "127.0.0.1:8000"),
				listenerAt(900, "[::1]:8000"),
			},
			processNames: map[int]string{888: "docker-proxy", 900: "node"},
			containers:   []dockerContainerInfo{workspaceContainer(workspace, loopbackV4)},
		}
		owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 8000)
		if owned {
			t.Fatalf("expected not owned when external process holds IPv6, got %+v", evidence)
		}
		if !evidence.ContainerMismatch {
			t.Fatalf("expected ContainerMismatch=true, got %+v", evidence)
		}
	})
}

func TestDualStackWildcardMatchingAndEndpointInspection(t *testing.T) {
	ctx := context.Background()

	t.Run("dual-stack [::]:port with IPV6_V6ONLY=0 matches 127.0.0.1:port when no IPv4 listener binds port", func(t *testing.T) {
		f := &provenanceFixture{
			now:      []socketListener{listenerV6At(500, "[::]:8000", false)},
			sessions: map[int]string{500: "chat-other"},
		}
		res := f.resolver(t.Context())
		_, ev := res.InspectEndpoint(ctx, "chat-1", "/workspace", netip.MustParseAddrPort("127.0.0.1:8000"))
		if len(ev.Holders) != 1 || ev.Holders[0].PID != 500 || ev.Holders[0].Kind != api.LoopbackHolderKindOtherSession {
			t.Fatalf("dual-stack [::]:8000 did not match 127.0.0.1:8000: %+v", ev)
		}
	})

	t.Run("IPv6-only [::]:port with IPV6_V6ONLY=1 does not match 127.0.0.1:port", func(t *testing.T) {
		f := &provenanceFixture{
			now:      []socketListener{listenerV6At(500, "[::]:8000", true)},
			sessions: map[int]string{500: "chat-other"},
		}
		res := f.resolver(t.Context())
		_, evV4 := res.InspectEndpoint(ctx, "chat-1", "/workspace", netip.MustParseAddrPort("127.0.0.1:8000"))
		if len(evV4.Holders) != 0 {
			t.Fatalf("IPv6-only [::]:8000 matched 127.0.0.1:8000: %+v", evV4.Holders)
		}
		_, evV6 := res.InspectEndpoint(ctx, "chat-1", "/workspace", netip.MustParseAddrPort("[::1]:8000"))
		if len(evV6.Holders) != 1 || evV6.Holders[0].PID != 500 {
			t.Fatalf("IPv6-only [::]:8000 did not match [::1]:8000: %+v", evV6.Holders)
		}
	})

	t.Run("[::]:port and 0.0.0.0:port remain separate and IPv4 listener answers 127.0.0.1:port", func(t *testing.T) {
		f := &provenanceFixture{
			now: []socketListener{
				listenerAt(400, "0.0.0.0:8000"),
				listenerV6At(500, "[::]:8000", false),
			},
			sessions: map[int]string{400: "chat-v4", 500: "chat-v6"},
		}
		res := f.resolver(t.Context())
		_, evPort := res.IsSessionOwned(ctx, "chat-1", "/workspace", 8000)
		if len(evPort.Holders) != 2 {
			t.Fatalf("expected 0.0.0.0:8000 and [::]:8000 kept separate, got %+v", evPort.Holders)
		}
		_, evV4 := res.InspectEndpoint(ctx, "chat-1", "/workspace", netip.MustParseAddrPort("127.0.0.1:8000"))
		if len(evV4.Holders) != 1 || evV4.Holders[0].PID != 400 {
			t.Fatalf("expected IPv4 listener 400 to answer 127.0.0.1:8000 when bound, got %+v", evV4.Holders)
		}
	})
}

func TestDescribePortHoldersFormatsOtherChatCopy(t *testing.T) {
	holders := []LoopbackHolder{
		{
			Kind:         api.LoopbackHolderKindOtherSession,
			PID:          1234,
			Addr:         netip.MustParseAddrPort("127.0.0.1:8000"),
			SessionID:    "sess-ttt",
			SessionTitle: "Tic Tac Toe Game with AI",
			ProjectID:    "proj-ttt",
			ProjectName:  "Tic-Tac-Toe",
			Command:      "python3 -m http.server 8000",
			Background:   true,
		},
	}
	got := DescribePortHolders(8000, holders, nil)
	want := "Port 8000 is served by `python3 -m http.server 8000`, a background command in the chat 'Tic Tac Toe Game with AI' in the project 'Tic-Tac-Toe'."
	if got != want {
		t.Fatalf("DescribePortHolders = %q, want %q", got, want)
	}
}

func TestLoopbackOwnershipPreExistingPortIsForeign(t *testing.T) {
	workspace := "/workspace/my-app"
	f := &provenanceFixture{
		atStart:      []socketListener{listenerAt(555, "127.0.0.1:3000")},
		now:          []socketListener{listenerAt(555, "127.0.0.1:3000")},
		processNames: map[int]string{555: "docker-proxy"},
		containers:   []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{IP: "127.0.0.1", PublicPort: 3000, LoopbackOnly: true})},
	}
	owned, evidence := f.resolver(t.Context()).IsSessionOwned(context.Background(), "chat-1", workspace, 3000)
	if owned || evidence.Method != ProvenancePreExisting {
		t.Fatalf("port listening at start: owned=%v evidence=%+v", owned, evidence)
	}
}

// When the start snapshot failed, a port's absence from it proves nothing.
func TestLoopbackOwnershipUnknownBaselineNeverCountsAbsence(t *testing.T) {
	workspace := "/workspace/my-app"
	f := &provenanceFixture{
		startErr:     errors.New("socket table unavailable"),
		now:          []socketListener{listenerAt(4242, "127.0.0.1:8000"), listenerAt(888, "127.0.0.1:3000")},
		sessions:     map[int]string{4242: "chat-1"},
		processNames: map[int]string{888: "docker-proxy"},
		containers:   []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{IP: "127.0.0.1", PublicPort: 3000, LoopbackOnly: true})},
	}
	p := f.resolver(t.Context())
	owned, evidence := p.IsSessionOwned(context.Background(), "chat-1", workspace, 3000)
	if owned || evidence.Method != ProvenanceUnverified {
		t.Fatalf("container port under an unknown baseline: owned=%v evidence=%+v", owned, evidence)
	}
	if owned, _ := p.IsSessionOwned(context.Background(), "chat-1", workspace, 8000); !owned {
		t.Fatal("lineage ownership does not depend on the start snapshot")
	}
}

func TestHeldByOtherSeparatesFreeOwnedAndForeignPorts(t *testing.T) {
	ctx := context.Background()
	f := &provenanceFixture{
		now:      []socketListener{listenerAt(4242, "127.0.0.1:8000"), listenerAt(900, "127.0.0.1:6379")},
		sessions: map[int]string{4242: "chat-1"},
	}
	p := f.resolver(t.Context())
	for port, want := range map[uint16]bool{8123: false, 8000: false, 6379: true} {
		if got := p.HeldByOther(ctx, "chat-1", "/workspace", port); got != want {
			t.Errorf("HeldByOther(%d) = %v, want %v", port, got, want)
		}
	}
	f.nowErr = errors.New("socket table unavailable")
	if !p.HeldByOther(ctx, "chat-1", "/workspace", 8123) {
		t.Error("an unreadable socket table must not report a port free")
	}
}

// A host that withholds sockets leaves a port's absence unknown. What was
// directly observed still decides, so a chat's own server keeps working.
func TestWithheldListenerTableNeverReportsAPortFree(t *testing.T) {
	ctx := context.Background()
	workspace := "/workspace/my-app"
	f := &provenanceFixture{
		withheld:   true,
		now:        []socketListener{listenerAt(4242, "127.0.0.1:8000")},
		sessions:   map[int]string{4242: "chat-1"},
		containers: []dockerContainerInfo{workspaceContainer(workspace, containerPortMapping{PublicPort: 3000, LoopbackOnly: true})},
	}
	p := f.resolver(t.Context())
	if !p.HeldByOther(ctx, "chat-1", workspace, 8123) {
		t.Error("a port missing from a withheld table was reported free")
	}
	if p.HeldByOther(ctx, "chat-1", workspace, 8000) {
		t.Error("a chat's observed listener was reported held by another")
	}
	if owned, evidence := p.IsSessionOwned(ctx, "chat-1", workspace, 8000); !owned || evidence.Method != ProvenanceLineage {
		t.Errorf("a chat's observed listener: owned=%v evidence=%+v", owned, evidence)
	}
	if owned, evidence := p.IsSessionOwned(ctx, "chat-1", workspace, 3000); owned || evidence.Method != ProvenanceUnverified {
		t.Errorf("container port under a withheld start snapshot: owned=%v evidence=%+v", owned, evidence)
	}
}

func TestHostListenersSeesALiveListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	defer ln.Close()
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	all, err := hostListeners(ctx)
	if err != nil {
		t.Skipf("host socket table unavailable: %v", err)
	}
	held := onPort(all.listeners, port)
	if len(held) != 1 || held[0].PID != os.Getpid() || held[0].Addr != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("listener on %d from the host table = %+v, want this process on 127.0.0.1", port, held)
	}
}

// loopbackHelperEnv makes the test binary act as a server a chat launched.
const loopbackHelperEnv = "LYCAON_TEST_LOOPBACK_LISTENER"

func TestLoopbackListenerHelper(t *testing.T) {
	if os.Getenv(loopbackHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	fmt.Println(ln.Addr().(*net.TCPAddr).Port)
	time.Sleep(30 * time.Second)
}

// A server a session's action launched is that session's, through the same
// lineage the egress broker attributes by, and nobody else's.
func TestLoopbackOwnershipFollowsARealLaunch(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	line, err := lineage.Open("command running dev server", "chat-live")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	cmd := osexec.Command(os.Args[0], "-test.run=^TestLoopbackListenerHelper$")
	cmd.Env = append(os.Environ(), loopbackHelperEnv+"=1")
	cmd.ExtraFiles = []*os.File{line.ChildFile()}
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "helper stdout", err)
	testutil.FailErr(t, "start helper", cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line.Started()
	var port uint64
	lines := bufio.NewScanner(stdout)
	for port == 0 && lines.Scan() {
		port, _ = strconv.ParseUint(strings.TrimSpace(lines.Text()), 10, 16)
	}
	if port == 0 {
		t.Fatalf("helper never reported its port: %v", lines.Err())
	}

	p := newLoopbackProvenance(t.Context(), hostListeners, lineageSessionOf, nil, lineage.ObserveSessionListener)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if owned, evidence := p.IsSessionOwned(ctx, "chat-live", "", uint16(port)); !owned {
		t.Fatalf("server launched by the session was not attributed to it: %+v", evidence)
	}
	if owned, _ := p.IsSessionOwned(ctx, "chat-other", "", uint16(port)); owned {
		t.Fatal("server launched by one session was attributed to another")
	}
}

// Every registered Docker context's endpoint is discovered, the current one
// first, after the endpoints the environment names and before the clients'
// default service sockets.
func TestLoopbackProvenanceDockerContextDiscovery(t *testing.T) {
	for i, current := range []string{"", "colima", "orbstack"} {
		home := t.TempDir()
		dockerDir := filepath.Join(home, ".docker")
		contexts := map[string]string{}
		for _, name := range []string{"colima", "orbstack"} {
			sum := sha256.Sum256([]byte(name))
			metaDir := filepath.Join(dockerDir, "contexts", "meta", hex.EncodeToString(sum[:]))
			testutil.FailErr(t, "create context metadata dir", os.MkdirAll(metaDir, 0o755))
			contexts[name] = filepath.Join(home, name+".sock")
			metaJSON := fmt.Sprintf(`{"Name":%q,"Endpoints":{"docker":{"Host":%q}}}`, name, "unix://"+contexts[name])
			testutil.FailErr(t, "write context metadata", os.WriteFile(filepath.Join(metaDir, "meta.json"), []byte(metaJSON), 0o644))
		}
		testutil.FailErr(t, "write docker config", os.WriteFile(filepath.Join(dockerDir, "config.json"), fmt.Appendf(nil, `{"currentContext":%q}`, current), 0o644))
		env := map[string]string{"HOME": home, "DOCKER_HOST": "unix:///named/docker.sock", "CONTAINERS_CONF": filepath.Join(home, "absent.conf")}
		if i%2 == 0 {
			// Podman's runtime directory defaults to the account's.
			env["XDG_RUNTIME_DIR"] = "/run/user/1000"
		}
		got := containerEngines(t.Context(), func(key string) string { return env[key] }, 1000, nil).sockets
		if len(got) != 6 || got[0] != "/named/docker.sock" || got[3] != "/var/run/docker.sock" || got[4] != "/run/user/1000/podman/podman.sock" || got[5] != "/run/podman/podman.sock" {
			t.Fatalf("current %q: sockets %q", current, got)
		}
		if !slices.Contains(got[1:3], contexts["colima"]) || !slices.Contains(got[1:3], contexts["orbstack"]) || (current != "" && got[1] != contexts[current]) {
			t.Fatalf("current %q: context sockets %q", current, got[1:3])
		}
	}
}

// Podman's local connections are discovered from containers.conf and the
// connections file, which overrides it by name; its default connection comes
// first, and connections reached over SSH name no host socket.
func TestLoopbackProvenancePodmanConnectionDiscovery(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, "containers.conf")
	testutil.FailErr(t, "write containers.conf", os.WriteFile(conf, []byte(`[engine]
active_service = "rootful"
[engine.service_destinations.rootful]
uri = "unix:///conf/rootful.sock"
[engine.service_destinations.shadowed]
uri = "unix:///conf/shadowed.sock"
[engine.service_destinations.remote]
uri = "ssh://core@127.0.0.1:2222/run/user/1000/podman/podman.sock"
`), 0o644))
	connections := filepath.Join(home, ".config", "containers", "podman-connections.json")
	testutil.FailErr(t, "create podman config dir", os.MkdirAll(filepath.Dir(connections), 0o755))
	for _, uid := range []int{0, 1000} {
		for fileDefault, want := range map[string][]string{
			"":       {"/conf/rootful.sock", "/file/local.sock", "/file/shadowed.sock"},
			"local":  {"/file/local.sock", "/conf/rootful.sock", "/file/shadowed.sock"},
			"remote": {"/file/local.sock", "/conf/rootful.sock", "/file/shadowed.sock"},
		} {
			file := fmt.Sprintf(`{"Connection":{"Default":%q,"Connections":{
				"shadowed":{"URI":"unix:///file/shadowed.sock"},
				"local":{"URI":"unix:///file/local.sock"}}}}`, fileDefault)
			testutil.FailErr(t, "write podman connections", os.WriteFile(connections, []byte(file), 0o644))
			env := map[string]string{"HOME": home, "CONTAINERS_CONF": conf}
			if uid == 0 {
				env["PODMAN_CONNECTIONS_CONF"] = connections
			}
			getenv := func(key string) string { return env[key] }
			got, machine := podmanConnectionSockets(getenv, uid)
			if !slices.Equal(got, want) || machine {
				t.Fatalf("uid %d default %q: sockets %q machine %v, want %q and no machine", uid, fileDefault, got, machine, want)
			}
			all := containerEngines(t.Context(), getenv, uid, nil).sockets
			if i := slices.Index(all, "/var/run/docker.sock"); i < len(want) || !slices.Equal(all[i-len(want):i], want) {
				t.Fatalf("uid %d default %q: podman sockets not ahead of the default sockets: %q", uid, fileDefault, all)
			}
		}
	}
}

// A declared Podman machine is inspected once, and its reported host socket is
// discovered; a failed inspection finds nothing, and with no machine declared
// nothing is inspected.
func TestLoopbackProvenancePodmanMachineInspection(t *testing.T) {
	const (
		podman5  = `[{"ConfigDir":{"Path":"/home/u/.config/containers/podman/machine/applehv"},"ConnectionInfo":{"PodmanSocket":{"Path":"/tmp/podman/podman-machine-default-api.sock"},"PodmanPipe":null},"Name":"podman-machine-default","Rootful":false,"State":"running","UserModeNetworking":true}]`
		podman4  = `[{"ConfigPath":{"Path":"/home/u/.config/containers/podman/machine/qemu/podman-machine-default.json"},"ConnectionInfo":{"PodmanSocket":{"Path":"/home/u/.local/share/containers/podman/machine/qemu/podman.sock"},"PodmanPipe":null},"Name":"podman-machine-default","State":"running"}]`
		noSocket = `[{"ConnectionInfo":{"PodmanSocket":null,"PodmanPipe":null},"Name":"podman-machine-default","State":"stopped"}]`
	)
	machineConnection := `{"Connection":{"Default":"podman-machine-default","Connections":{"podman-machine-default":{"URI":"ssh://core@127.0.0.1:50000/run/user/501/podman/podman.sock","IsMachine":true}}}}`
	plainConnection := `{"Connection":{"Connections":{"local":{"URI":"unix:///file/local.sock"}}}}`
	for name, tc := range map[string]struct {
		connections string
		output      string
		err         error
		calls       int
		want        []string
		fact        podmanMachineDiscovery
	}{
		"podman 5":       {connections: machineConnection, output: podman5, calls: 1, want: []string{"/tmp/podman/podman-machine-default-api.sock"}, fact: podmanMachineFound},
		"podman 4":       {connections: machineConnection, output: podman4, calls: 1, want: []string{"/home/u/.local/share/containers/podman/machine/qemu/podman.sock"}, fact: podmanMachineFound},
		"no socket":      {connections: machineConnection, output: noSocket, calls: 1, fact: podmanMachineNoSocket},
		"failed inspect": {connections: machineConnection, err: exec.ErrTimeout, calls: 1, fact: podmanMachineUnavailable},
		"no machine":     {connections: plainConnection, output: podman5, calls: 0, want: []string{"/file/local.sock"}, fact: podmanMachineUndeclared},
	} {
		home := t.TempDir()
		connections := filepath.Join(home, "podman-connections.json")
		testutil.FailErr(t, "write podman connections", os.WriteFile(connections, []byte(tc.connections), 0o644))
		env := map[string]string{"HOME": home, "CONTAINERS_CONF": filepath.Join(home, "absent.conf"), "PODMAN_CONNECTIONS_CONF": connections}
		calls := 0
		inspect := func(context.Context) ([]byte, error) {
			calls++
			return []byte(tc.output), tc.err
		}
		got := containerEngines(t.Context(), func(key string) string { return env[key] }, 1000, inspect)
		want := append(slices.Clone(tc.want), "/var/run/docker.sock", "/run/user/1000/podman/podman.sock", "/run/podman/podman.sock")
		if calls != tc.calls || got.podmanMachine != tc.fact || !slices.Equal(got.sockets, want) {
			t.Fatalf("%s: calls %d fact %q sockets %q, want %d %q %q", name, calls, got.podmanMachine, got.sockets, tc.calls, tc.fact, want)
		}
	}
}

func TestQueryDockerContainersOverSocket(t *testing.T) {
	f, err := os.CreateTemp("/tmp", "d-*.sock")
	testutil.FailErr(t, "create temp sock path", err)
	sockPath := f.Name()
	_ = f.Close()
	_ = os.Remove(sockPath)
	defer func() { _ = os.Remove(sockPath) }()

	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen on unix socket", err)
	defer ln.Close()

	mockDockerResponse := `[
		{
			"Names": ["/test-web-1"],
			"Ports": [
				{"IP": "127.0.0.1", "PublicPort": 8080},
				{"IP": "0.0.0.0", "PublicPort": 8081},
				{"IP": "::", "PublicPort": 8081},
				{"IP": "::1", "PublicPort": 8082}
			],
			"Labels": {
				"com.docker.compose.project.working_dir": "/workspace/test-proj",
				"com.docker.compose.project": "test-proj"
			}
		}
	]`
	srv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1.41/containers/json" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(mockDockerResponse))
				return
			}
			http.NotFound(w, r)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	ctx := t.Context()
	containers, err := queryDockerContainersOverSocket(ctx, sockPath)
	testutil.FailErr(t, "query containers", err)
	if len(containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(containers))
	}
	c := containers[0]
	if c.Name != "test-web-1" || c.WorkingDir != "/workspace/test-proj" {
		t.Fatalf("container identity = %+v", c)
	}
	loopback := map[uint16][]bool{}
	for _, m := range c.Ports {
		loopback[m.PublicPort] = append(loopback[m.PublicPort], m.LoopbackOnly)
	}
	want := map[uint16][]bool{8080: {true}, 8081: {false, false}, 8082: {true}}
	if !reflect.DeepEqual(loopback, want) {
		t.Fatalf("published loopback facts = %v, want %v", loopback, want)
	}
}

func TestSandboxPortBrokersDescribeHoldersOnApprovalCards(t *testing.T) {
	ctx := t.Context()
	fixture := &provenanceFixture{
		now: []socketListener{
			listenerAt(401, "127.0.0.1:8000"),
			listenerAt(888, "[::1]:8000"),
			listenerAt(412, "127.0.0.1:5432"),
		},
		sessions: map[int]string{
			401: "session-other",
		},
		processNames: map[int]string{
			401: "python3",
			888: "docker-proxy",
			412: "postgres",
		},
		meta: map[string]holderSessionMeta{
			"session-other": {
				RootSessionID: "session-other",
				SessionTitle:  "Tic Tac Toe Game with AI",
				ProjectID:     "proj-ttt",
				ProjectName:   "Tic-Tac-Toe",
				Handle:        "bg-1",
				Command:       "python3 -m http.server 8000",
				Background:    true,
			},
		},
		containers: []dockerContainerInfo{
			{
				ID:         "container-web-1",
				Name:       "web-1",
				WorkingDir: "/workspace/current",
				Ports: []containerPortMapping{
					{IP: "127.0.0.1", PublicPort: 8000, LoopbackOnly: true},
				},
			},
		},
	}
	res := fixture.resolver(ctx)

	portBroker := &LocalNetworkCheckpointBroker{Provenance: res}
	connectCard, err := portBroker.buildPortCard(t.Context(), localPortCardInput{
		ProjectID:        "proj-current",
		ProjectDir:       "/workspace/current",
		ToolName:         "bash",
		Command:          "python3 client.py",
		ConnectRequested: true,
		ConnectPorts:     []uint16{8000},
	}, "session-current", "session-current")
	if err != nil {
		t.Fatalf("build loopback card: %v", err)
	}
	wantLead8000 := "Port 8000 (127.0.0.1) is served by `python3 -m http.server 8000`, a background command (bg-1) in the chat 'Tic Tac Toe Game with AI' in the project 'Tic-Tac-Toe'. Port 8000 (::1) is held by external process `docker-proxy` (PID 888) running outside Painted Wolf Code. Container web-1 in this chat publishes port 8000 on IPv4 (127.0.0.1)."
	if connectCard.Plan.Presentation.Lead != wantLead8000 {
		t.Fatalf("loopback card lead = %q, want %q", connectCard.Plan.Presentation.Lead, wantLead8000)
	}
	if holders := connectCard.Plan.Subject.Targets[0].Holders; len(holders) != 2 {
		t.Fatalf("loopback card holders = %#v, want 2 entries", holders)
	}
	if connectCard.Plan.Subject.Targets[0].Details["container_mismatch"] != true {
		t.Fatalf("expected container_mismatch=true on target details, got %#v", connectCard.Plan.Subject.Targets[0].Details)
	}

	listenCard, err := portBroker.buildPortCard(t.Context(), localPortCardInput{
		ProjectID:       "proj-current",
		ProjectDir:      "/workspace/current",
		ToolName:        "bash",
		Command:         "postgres -D data",
		ListenRequested: true,
		ListenPorts:     []uint16{5432},
	}, "session-current", "session-current")
	if err != nil {
		t.Fatalf("build listen card: %v", err)
	}
	wantLead5432 := "Port 5432 is held by external process `postgres` (PID 412) running outside Painted Wolf Code."
	if listenCard.Plan.Presentation.Lead != wantLead5432 {
		t.Fatalf("listen card lead = %q, want %q", listenCard.Plan.Presentation.Lead, wantLead5432)
	}
}

func TestQueryDockerContainersClosesItsConnection(t *testing.T) {
	dir, err := os.MkdirTemp("", "docker") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	testutil.FailErr(t, "listen on docker socket", err)
	closed := make(chan struct{})
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"Id":"abc","Names":["/web"]}]`))
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				close(closed)
			}
		},
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	containers, err := queryDockerContainersOverSocket(context.Background(), listener.Addr().String())
	testutil.FailErr(t, "query docker containers", err)
	if len(containers) != 1 || containers[0].Name != "web" {
		t.Fatalf("containers = %+v", containers)
	}
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("docker socket connection stayed open after the query returned")
	}
}
