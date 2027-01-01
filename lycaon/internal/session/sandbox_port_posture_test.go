package session

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessionexecution "github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// fixedProvenance states which ports this chat serves and which a listener it
// does not own already holds.
type fixedProvenance struct {
	owned map[uint16]bool
	held  map[uint16]bool
}

func (f fixedProvenance) IsSessionOwned(_ context.Context, _, _ string, port uint16) (bool, ProvenanceEvidence) {
	if f.owned[port] {
		return true, ProvenanceEvidence{Method: ProvenanceLineage}
	}
	return false, ProvenanceEvidence{Method: ProvenanceUnverified}
}

func (f fixedProvenance) ObserveSessionListener(_ context.Context, _ string, endpoint netip.AddrPort) (string, bool, error) {
	if f.owned[endpoint.Port()] {
		return "fixture-resource", true, nil
	}
	return "", false, nil
}

func (f fixedProvenance) HeldByOther(_ context.Context, _, _ string, port uint16) bool {
	return f.held[port]
}

func postureOf(p gate.Posture) func(string) gate.Posture {
	return func(string) gate.Posture { return p }
}

type portBrokers struct {
	gate                 *settings.RuleApprovalGate
	listenRT, loopbackRT *approvalstate.SandboxPortGrantRuntime
	listen               tools.LocalListenGate
	loopback             tools.LoopbackConnectGate
	network              *LocalNetworkCheckpointBroker
}

func newPortBrokers(posture gate.Posture, prov LoopbackProvenanceResolver) portBrokers {
	store, _ := settings.NewApprovalStoreAt(filepath.Join(os.TempDir(), "port-posture-nonexistent-"+uuid.NewString()+".yaml"))
	gateStore := settings.NewRuleApprovalGate(store, settings.Sources{}).(*settings.RuleApprovalGate)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(gateStore.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT.SetPortGrantsSource(gateStore.PortGrants, approvalstate.PortDirectionConnect)
	net := &LocalNetworkCheckpointBroker{
		Store:      brokerChats{},
		Listen:     listenRT,
		Loopback:   loopbackRT,
		Authority:  gateStore,
		Provenance: prov,
		Posture:    postureOf(posture),
	}
	return portBrokers{
		gate:     gateStore,
		listenRT: listenRT, loopbackRT: loopbackRT,
		listen:   net.ListenGate(),
		loopback: net.LoopbackGate(),
		network:  net,
	}
}

func (b portBrokers) listenOn(t *testing.T, chatID string, ports ...uint16) {
	t.Helper()
	res, err := b.listen.Await(context.Background(), tools.LocalListenAsk{SessionID: chatID, ProjectDir: "/tmp/proj", Ports: ports})
	if err != nil {
		t.Fatalf("listen Await: %v", err)
	}
	if !res.Authorized || res.Raised {
		t.Fatalf("listen on %v: authorized=%v raised=%v, want silent", ports, res.Authorized, res.Raised)
	}
}

func (b portBrokers) connect(t *testing.T, chatID string, ports ...uint16) tools.LoopbackConnectResult {
	t.Helper()
	res, err := b.loopback.Await(context.Background(), tools.LoopbackConnectAsk{SessionID: chatID, ProjectDir: "/tmp/proj", Ports: ports})
	if err != nil {
		t.Fatalf("loopback Await: %v", err)
	}
	return res
}

func TestPortBrokersPostureNuances(t *testing.T) {
	t.Parallel()

	t.Run("LightPostureIsSilentForListenAndLoopback", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureLight, fixedProvenance{})
		b.listenOn(t, "chat-1", 8123)
		if res := b.connect(t, "chat-1", 6379); !res.Authorized || res.Raised {
			t.Fatalf("loopback in light posture: authorized=%v raised=%v, want silent", res.Authorized, res.Raised)
		}
	})

	t.Run("BalancedListenRequestDoesNotAuthorizeUnboundConnect", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{})
		b.listenOn(t, "chat-2", 8123)
		if res := b.connect(t, "chat-2", 8123); res.Authorized {
			t.Fatal("listen request authorized connect before an owned listener existed")
		}
		if res := b.connect(t, "chat-2", 8124); res.Authorized {
			t.Fatal("a listener grant co-authorized a port it did not declare")
		}
	})

	t.Run("BalancedPostureRequiresApprovalForForeignService", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{held: map[uint16]bool{6379: true}})
		if res := b.connect(t, "chat-3", 6379); res.Authorized {
			t.Fatal("foreign loopback connect in balanced posture must not be automatically authorized")
		}
	})
}

func TestPortBrokersProvenanceNuances(t *testing.T) {
	t.Parallel()

	t.Run("BalancedPostureIsSilentForChatOwnedService", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{owned: map[uint16]bool{3000: true}})
		if res := b.connect(t, "chat-owned", 3000); !res.Authorized || res.Raised || !res.RequiresOwnedListener {
			t.Fatalf("chat-owned service in balanced posture: authorized=%v raised=%v, want silent", res.Authorized, res.Raised)
		}
	})

	// Ownership feeds the verdict; it never records a lease a posture's ask
	// would then skip.
	t.Run("StrictDenialOfOwnedServiceSurvivesRetry", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureStrict, fixedProvenance{owned: map[uint16]bool{8000: true}})
		checkpoints := &cannedWriteRootCheckpoints{approve: false}
		b.network.Checkpoints = checkpoints
		first := b.connect(t, "chat-strict", 8000)
		if first.Authorized || !first.Raised || checkpoints.requested == nil {
			t.Fatalf("strict connect to an owned service: %+v, want a denied ask", first)
		}
		retry := b.connect(t, "chat-strict", 8000)
		if retry.Authorized {
			t.Fatalf("retry after a strict denial was authorized: %+v", retry)
		}
		if granted, _ := b.loopbackRT.SessionPortsForProject("chat-strict", ""); granted {
			t.Fatal("a denied strict ask left a connect lease behind")
		}
	})
}

func TestListenRequestsNeverSupplyConnectAuthority(t *testing.T) {
	t.Parallel()

	t.Run("UnnarrowedListenCarriesNoConnectAuthority", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{held: map[uint16]bool{6379: true}})
		b.listenOn(t, "chat-any")
		if granted, ports := b.loopbackRT.SessionPortsForProject("chat-any", ""); granted {
			t.Fatalf("listen on any port co-granted connect to %v", ports)
		}
		if res := b.connect(t, "chat-any", 6379); res.Authorized {
			t.Fatal("listen on any port made a foreign service reachable")
		}
	})

	t.Run("ListenOnAForeignPortCarriesNoConnectAuthority", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{held: map[uint16]bool{5432: true}})
		b.listenOn(t, "chat-db", 5432)
		if res := b.connect(t, "chat-db", 5432); res.Authorized {
			t.Fatal("declaring a listener on a foreign service's port made it reachable")
		}
	})

	t.Run("CombinedAskOnAForeignPortStillAsks", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{held: map[uint16]bool{5432: true}})
		res, err := b.network.AwaitCombined(context.Background(), tools.LocalNetworkAsk{
			SessionID: "chat-db", ProjectDir: "/tmp/proj", ListenPorts: []uint16{5432}, ConnectPorts: []uint16{5432},
		})
		if err != nil {
			t.Fatalf("AwaitCombined: %v", err)
		}
		if res.Authorized {
			t.Fatal("a combined listen+connect ask on a foreign service's port was silent")
		}
	})

	t.Run("CombinedAskOnAFreePortRequiresConnectApproval", func(t *testing.T) {
		t.Parallel()

		b := newPortBrokers(gate.PostureBalanced, fixedProvenance{})
		res, err := b.network.AwaitCombined(context.Background(), tools.LocalNetworkAsk{
			SessionID: "chat-web", ProjectDir: "/tmp/proj", ListenPorts: []uint16{8123}, ConnectPorts: []uint16{8123},
		})
		if err != nil {
			t.Fatalf("AwaitCombined: %v", err)
		}
		if res.Authorized {
			t.Fatalf("combined free-port request bypassed independent connect approval: %+v", res)
		}
	})
}

func TestAutomaticOwnedLoopbackNeverCreatesAStickyLease(t *testing.T) {
	owned := map[uint16]bool{8123: true}
	brokers := newPortBrokers(gate.PostureBalanced, fixedProvenance{owned: owned})
	first := brokers.connect(t, "fixture-chat", 8123)
	if !first.Authorized || !first.RequiresOwnedListener {
		t.Fatalf("owned observation lost mediated condition: %+v", first)
	}
	if granted, ports := brokers.loopbackRT.SessionPortsForProject("fixture-chat", ""); granted {
		t.Fatalf("ownership observation cached connect ports %v", ports)
	}
	delete(owned, 8123)
	if next := brokers.connect(t, "fixture-chat", 8123); next.Authorized {
		t.Fatal("closed or foreign-rebound listener retained automatic authority")
	}
	_, _ = brokers.gate.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_fixture_8123", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "fixture-chat",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8123 (connect)", LocalPort: &hitl.LocalPort{Port: 8123, Connect: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "connecting to local port 8123",
	})
	explicit := brokers.connect(t, "fixture-chat", 8123)
	if !explicit.Authorized || explicit.RequiresOwnedListener {
		t.Fatalf("independent approved connect authority was lost: %+v", explicit)
	}
}

type endpointProvenance struct {
	fixedProvenance
	endpoints map[netip.AddrPort]struct {
		id    string
		owned bool
		err   error
	}
}

func (p endpointProvenance) ObserveSessionListener(_ context.Context, _ string, endpoint netip.AddrPort) (string, bool, error) {
	obs, ok := p.endpoints[endpoint]
	if !ok {
		return "", false, nil
	}
	return obs.id, obs.owned, obs.err
}

func TestLoopbackAllHolderConvergenceAndIncompleteObservation(t *testing.T) {
	t.Parallel()
	v4 := netip.MustParseAddrPort("127.0.0.1:8123")
	v6 := netip.MustParseAddrPort("[::1]:8123")

	t.Run("AllLoopbackHoldersOwned", func(t *testing.T) {
		t.Parallel()
		prov := endpointProvenance{
			endpoints: map[netip.AddrPort]struct {
				id    string
				owned bool
				err   error
			}{
				v4: {id: "res-v4", owned: true},
				v6: {id: "res-v6", owned: true},
			},
		}
		b := newPortBrokers(gate.PostureBalanced, prov)
		if res := b.connect(t, "chat-dual", 8123); !res.Authorized || !res.RequiresOwnedListener {
			t.Fatalf("converged dual-stack owned listeners were not admitted: %+v", res)
		}
	})

	t.Run("SecondForeignHolderRequiresApproval", func(t *testing.T) {
		t.Parallel()
		prov := endpointProvenance{
			endpoints: map[netip.AddrPort]struct {
				id    string
				owned bool
				err   error
			}{
				v4: {id: "res-v4", owned: true},
				v6: {id: "res-foreign", owned: false},
			},
		}
		b := newPortBrokers(gate.PostureBalanced, prov)
		if res := b.connect(t, "chat-shared", 8123); res.Authorized {
			t.Fatalf("port shared with foreign holder bypassed approval: %+v", res)
		}
		combined, err := b.network.AwaitCombined(context.Background(), tools.LocalNetworkAsk{
			SessionID: "chat-shared", ProjectDir: "/tmp/proj", ListenPorts: []uint16{8123}, ConnectPorts: []uint16{8123},
		})
		if err != nil || combined.Authorized {
			t.Fatalf("combined ask on shared port bypassed approval: %+v err=%v", combined, err)
		}
	})

	t.Run("HeldByOtherBlocksPartialFamilyOwnership", func(t *testing.T) {
		t.Parallel()
		prov := endpointProvenance{
			fixedProvenance: fixedProvenance{held: map[uint16]bool{8123: true}},
			endpoints: map[netip.AddrPort]struct {
				id    string
				owned bool
				err   error
			}{
				v4: {id: "res-v4", owned: true},
			},
		}
		b := newPortBrokers(gate.PostureBalanced, prov)
		if res := b.connect(t, "chat-held", 8123); res.Authorized {
			t.Fatalf("port held by other bypassed approval: %+v", res)
		}
	})

	t.Run("IncompleteObservationRetainsOrdinaryApproval", func(t *testing.T) {
		t.Parallel()
		prov := endpointProvenance{
			endpoints: map[netip.AddrPort]struct {
				id    string
				owned bool
				err   error
			}{
				v4: {id: "res-v4", owned: true},
				v6: {err: errors.New("incomplete holder observation")},
			},
		}
		b := newPortBrokers(gate.PostureBalanced, prov)
		if res := b.connect(t, "chat-partial", 8123); res.Authorized {
			t.Fatalf("incomplete listener observation bypassed approval: %+v", res)
		}
		combined, err := b.network.AwaitCombined(context.Background(), tools.LocalNetworkAsk{
			SessionID: "chat-partial", ProjectDir: "/tmp/proj", ListenPorts: []uint16{8123}, ConnectPorts: []uint16{8123},
		})
		if err != nil || combined.Authorized {
			t.Fatalf("combined ask with incomplete observation bypassed approval: %+v err=%v", combined, err)
		}
	})

	t.Run("DefaultLoopbackProvenanceExactSessionListener", func(t *testing.T) {
		t.Parallel()
		nativeIdentity := "native-before"
		fixture := &provenanceFixture{
			now:            []socketListener{listenerAt(4242, "127.0.0.1:8123"), listenerAt(4243, "[::1]:8123")},
			sessions:       map[int]string{4242: "chat-1", 4243: "chat-1"},
			nativeObserver: func(context.Context, string, netip.AddrPort) (string, bool, error) { return nativeIdentity, true, nil },
		}
		prov := fixture.resolver(t.Context())
		b := newPortBrokers(gate.PostureBalanced, prov)
		res := b.connect(t, "chat-1", 8123)
		if !res.Authorized || !res.RequiresOwnedListener {
			t.Fatalf("DefaultLoopbackProvenance dual-stack owned listeners rejected: %+v", res)
		}
		beforeID, ok := ObserveOwnedSessionListener(t.Context(), prov, "chat-1", v4)
		if !ok || beforeID == "" {
			t.Fatalf("ObserveOwnedSessionListener(v4) = %q, %v; want owned resource ID", beforeID, ok)
		}

		// Close and rebind by another session process changes the resource ID, revoking prior dial observation.
		fixture.now = []socketListener{listenerAt(4244, "127.0.0.1:8123")}
		fixture.sessions[4244] = "chat-1"
		nativeIdentity = "native-replacement"
		afterID, ok := ObserveOwnedSessionListener(t.Context(), prov, "chat-1", v4)
		if !ok || afterID == "" || afterID == beforeID {
			t.Fatalf("rebind resource ID = %q (ok=%v), want distinct from %q", afterID, ok, beforeID)
		}

		// Second foreign holder on IPv6 revokes automatic ownership across the port.
		fixture.now = []socketListener{listenerAt(4244, "127.0.0.1:8123"), listenerAt(900, "[::1]:8123")}
		if res := b.connect(t, "chat-1", 8123); res.Authorized {
			t.Fatalf("foreign holder on IPv6 bypassed approval: %+v", res)
		}
		if id, ok := ObserveOwnedSessionListener(t.Context(), prov, "chat-1", v4); ok || id != "" {
			t.Fatalf("foreign co-holder still observed as owned: id=%q ok=%v", id, ok)
		}

		// Incomplete holder PID observation retains ordinary approval.
		fixture.now = []socketListener{listenerAt(4244, "127.0.0.1:8123"), listenerAt(0, "[::1]:8123")}
		if res := b.connect(t, "chat-1", 8123); res.Authorized {
			t.Fatalf("incomplete holder PID bypassed approval: %+v", res)
		}
	})
}

func sandboxServicePermission() *hitl.SecretPermission {
	recipient := secretmatch.Recipient{ID: "service", Label: "http://localhost:8080", Surface: secretmatch.SurfaceHTTPRequest, Kind: secretmatch.DestinationService}
	grant := hitl.ApprovalGrant{ID: "secret", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project",
		Predicate:          hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySecret, Pattern: secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{"value"})},
		SecretFingerprints: []string{"value"}, SecretRecipients: []secretmatch.Recipient{recipient}, Witness: hitl.SecretReleaseWitness([]secretmatch.Recipient{recipient})}
	return &hitl.SecretPermission{ConnectPorts: []uint16{8080}, Fingerprints: []secretmatch.SecretFingerprint{"value"},
		Screen: hitl.SecretScreen{Surface: string(recipient.Surface), Managed: true, SecretNames: []string{"Service password"}, Recipients: []secretmatch.Recipient{recipient}, DestinationID: recipient.ID, DestinationLabel: recipient.Label, DestinationKind: recipient.Kind, OriginKind: secretmatch.OriginField, SourcePath: "arguments"},
		Offers: []hitl.ApprovalGrantOffer{{ID: grant.ID, Rung: hitl.ApprovalRungChat, Scope: grant.Scope, Grant: grant, Coverage: "service password at the named origin"}},
	}
}

func TestLocalCapabilityCardsComposeSecretPermission(t *testing.T) {
	permission := sandboxServicePermission()
	broker := &LocalNetworkCheckpointBroker{}
	loopback, err := broker.buildPortCard(t.Context(), localPortCardInput{
		ProjectID: "project", ToolName: "http_request", SecretPermission: permission,
		ConnectRequested: true, ConnectPorts: []uint16{8080},
	}, "chat", "chat")
	testutil.FailErr(t, "build combined HTTP permission", err)
	combined, err := broker.buildPortCard(t.Context(), localPortCardInput{
		ProjectID: "project", ToolName: "command", ListenRequested: true, ListenPorts: []uint16{8080}, ConnectRequested: true, ConnectPorts: []uint16{8080}, SecretPermission: permission,
	}, "chat", "chat")
	testutil.FailErr(t, "build combined process permission", err)
	for _, card := range []sandboxAskCard{loopback, combined} {
		connections := 0
		for _, target := range card.Plan.Subject.Targets {
			if target.Kind == "local_port" {
				connections++
			}
		}
		if connections != 1 {
			t.Fatalf("combined card has %d local_port targets, want one", connections)
		}
		selected, _ := card.Plan.Option(card.Plan.RecommendedOptionID)
		want := hitl.ApprovalRungChat
		if selected.Rung != want {
			t.Fatalf("primary=%s want %s", selected.Rung, want)
		}
		if card.Plan.Presentation.Location == nil {
			t.Fatal("compound disclosure lost its recipients")
		}
		for _, option := range card.Plan.Options {
			if !option.Disabled && option.Rung == hitl.ApprovalRungChat {
				grants := 0
				for _, delta := range option.Authority {
					if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Category == hitl.ApprovalGrantCategoryLocalPort && delta.Grant.Predicate.LocalPort != nil && delta.Grant.Predicate.LocalPort.Connect {
						grants++
					}
				}
				if grants != 1 {
					t.Fatalf("combined chat option installs %d local_port connect grants, want one", grants)
				}
			}
			if option.Kind == hitl.ApprovalOptionQuiet && !option.Disabled {
				t.Fatal("a quiet could omit secret review")
			}
		}
	}
}

func TestNudgeCoordinatorScanDoneWakesOnlyTheSessionThatRequestedTheScan(t *testing.T) {
	store := storetest.New(t, "p1")
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)

	requester, err := store.Sessions.Create(context.Background(), api.CreateSessionRequest{ProjectID: "p1"}, "p1")
	testutil.FailErr(t, "create requesting session", err)
	sameProject, err := store.Sessions.Create(context.Background(), api.CreateSessionRequest{ProjectID: "p1"}, "p1")
	testutil.FailErr(t, "create same-project session", err)

	finished := api.CodeScan{ID: "scan-1", CanonicalPath: "/tmp/project-a", Status: api.CodeScanStatusComplete, Trigger: api.ScanTriggerScanPack}
	settledAt := timelayout.Format(time.Now().UTC())
	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, trigger, created_at, reuse_key)
		VALUES (?, ?, '["security"]', ?, ?, ?, 'scan-1')`, finished.ID, finished.CanonicalPath, finished.Status, finished.Trigger, settledAt)
	testutil.FailErr(t, "seed the finished scan", err)
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, ?)`, requester.ID, finished.ID, settledAt)
	testutil.FailErr(t, "bind the scan to the session that requested it", err)
	tx, err := store.DB().BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin settlement", err)
	testutil.FailErr(t, "record the owed scan", owedresults.OpenScanTx(t.Context(), tx, finished.ID, time.Now().UTC()))
	testutil.FailErr(t, "commit settlement", tx.Commit())
	mgr.Coordinator.Scans.OwedSessions = func(ctx context.Context, scanID string) ([]string, error) {
		return owedresults.SessionsOwedScan(ctx, store.DB(), scanID)
	}
	mgr.Coordinator.Owed.Scan = func(context.Context, string) (*api.CodeScan, error) { return &finished, nil }

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	deadline := time.Now().UTC().Add(10 * time.Minute)
	scanTriggers := []loopwake.WaitTrigger{loopwake.WaitTriggerTimer, loopwake.WaitTriggerScanDone}
	loop.Waits.EnterSleep(context.Background(), requester.ID, deadline, "waiting for scan", scanTriggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	loop.Waits.EnterSleep(context.Background(), sameProject.ID, deadline, "waiting for scan", scanTriggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)

	mgr.Coordinator.Scans.Finished(context.Background(), finished)

	if loop.Waits.IsSleeping(requester.ID) {
		t.Fatal("scan completion must wake the session that requested the scan")
	}
	if !loop.Waits.IsSleeping(sameProject.ID) {
		t.Fatal("scan completion must not wake a session in the same project that did not request it")
	}
}

type failingTurnClient struct{ failure error }

func (c failingTurnClient) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, c.failure
}

func (c failingTurnClient) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, c.failure
}

func TestFailedExecutionsReportOnceAndRetainTypedErrors(t *testing.T) {
	for _, entry := range []string{"prompt", "submission", "host"} {
		t.Run(entry, func(t *testing.T) {
			ctx := t.Context()
			mgr, st := newTestManager(t)
			provider := &failure.ProviderEmptyCompletionError{ProviderID: "fixture"}
			mgr.Coordinator.Model.LLM = failingTurnClient{provider}
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create failure session", err)
			var delivered []error
			mgr.Runner.Turns.SetFailureSink(func(_ context.Context, id string, cause error) {
				if id != sess.ID {
					t.Errorf("failure session = %s", id)
				}
				delivered = append(delivered, cause)
			})
			switch entry {
			case "prompt":
				_, err = mgr.Submissions.Prompt(ctx, sess.ID, "Continue.")
			case "submission":
				in := promptinput.Input{TurnKind: turnkind.User, Text: "Continue."}
				row, _, admitErr := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
				testutil.FailErr(t, "admit failure submission", admitErr)
				_, err = mgr.Submissions.RunPromptSubmission(ctx, row.ID)
			case "host":
				_, err = mgr.Submissions.LoopWake(ctx, sess.ID)
			}
			if len(delivered) != 1 || !errors.Is(delivered[0], provider) || !errors.Is(err, provider) {
				t.Fatalf("delivery = %v, returned = %v; want one typed failure", delivered, err)
			}
			if sessionexecution.UnreportedTurnFailure(err) != nil {
				t.Fatalf("caller would report the failure again: %v", err)
			}
		})
	}
}

func TestFailedTurnBlocksAutomaticAdmissionButAllowsExplicitRetry(t *testing.T) {
	mgr, st := newTestManager(t)
	provider := &failure.ProviderEmptyCompletionError{ProviderID: "fixture"}
	mgr.Coordinator.Model.LLM = failingTurnClient{provider}
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	failures := 0
	mgr.Runner.Turns.SetFailureSink(func(context.Context, string, error) { failures++ })
	for attempt := 1; attempt <= 2; attempt++ {
		_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "Try again.")
		if !errors.Is(err, provider) || failures != attempt {
			t.Fatalf("explicit attempt %d: failures=%d error=%v", attempt, failures, err)
		}
		last, err := st.Turns.LatestTurnHeadState(t.Context(), sess.ID)
		testutil.FailErr(t, "read failed turn", err)
		if last.Status != store.TurnStatusFailed {
			t.Fatalf("turn status=%s", last.Status)
		}
		loop := mgr.Coordinator.Runtime.CoordinatorLoop()
		loop.Nudges.Nudge(t.Context(), sess.ID, anchor.PhaseAdvanced, "", "", anchor.Envelope{})
		if !loop.Nudges.HasPendingLoopWakes(sess.ID) {
			t.Fatal("failed turn discarded a new wake")
		}
		if !mgr.Admission.RoundComplete(t.Context(), sess.ID) {
			t.Fatal("held wake blocked new user input")
		}
		observed, err := mgr.Observations.Tree(t.Context(), sess.ID)
		testutil.FailErr(t, "observe settled failure", err)
		for _, blocker := range observed.Blockers {
			if blocker.Kind == "continuation" {
				t.Fatal("held wake reported active continuation")
			}
		}
		admitted := false
		_, err = mgr.Submissions.HostTurnWithAdmission(t.Context(), sess.ID, store.PromptSubmissionOriginLoopWake, promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: "loop_wake"}}, &store.SubmissionAdmission{AfterCommit: func() error { admitted = true; return nil }})
		testutil.FailErr(t, "held automatic turn", err)
		if admitted || failures != attempt {
			t.Fatalf("automatic retry: admitted=%v failures=%d", admitted, failures)
		}
	}
}

// TestLocalPortGrantSingleRecordAndDirectionIsolation verifies I8 and direction
// isolation: one approval for listen+connect installs one grant in the gate's
// store, Saved approvals lists it once, revoking removes both directions at the
// boundary, and a single-direction grant never covers the other direction.
func TestLocalPortGrantSingleRecordAndDirectionIsolation(t *testing.T) {
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	storePath := filepath.Join(t.TempDir(), "approvals.yaml")
	approvalStore, err := settings.NewApprovalStoreAt(storePath)
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gateStore := settings.NewRuleApprovalGate(approvalStore, settings.Sources{})
	ruleGate := gateStore.(*settings.RuleApprovalGate)

	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionConnect)

	broker := &LocalNetworkCheckpointBroker{
		Store:     testutil.StandaloneChats{},
		Listen:    listenRT,
		Loopback:  loopbackRT,
		Authority: gateStore,
	}

	// Build a combined listen+connect card for port 8765.
	card, err := broker.buildPortCard(t.Context(), localPortCardInput{
		ProjectID:        "proj-1",
		ProjectDir:       "/tmp/proj",
		ToolName:         "command",
		Command:          "node server.js",
		ListenRequested:  true,
		ListenPorts:      []uint16{8765},
		ConnectRequested: true,
		ConnectPorts:     []uint16{8765},
	}, "chat-1", "chat-1")
	testutil.FailErr(t, "build combined port card", err)
	if card.Plan.Subject.Kind != hitl.ApprovalSubjectLocalPort {
		t.Fatalf("subject kind = %q, want local_port", card.Plan.Subject.Kind)
	}
	if len(card.Plan.Subject.Targets) != 1 {
		t.Fatalf("targets = %d, want 1 (port 8765 named once)", len(card.Plan.Subject.Targets))
	}

	// Install the chat option's authority into the gate store.
	var chatOpt hitl.ApprovalOption
	for _, opt := range card.Plan.Options {
		if opt.Rung == hitl.ApprovalRungChat && !opt.Disabled {
			chatOpt = opt
			break
		}
	}
	if len(chatOpt.Authority) != 1 {
		t.Fatalf("chat option authority count = %d, want 1", len(chatOpt.Authority))
	}
	delta := chatOpt.Authority[0]
	if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil {
		t.Fatalf("chat option delta = %+v, want grant", delta)
	}
	created, err := gateStore.ApplyGrant(*delta.Grant)
	testutil.FailErr(t, "ApplyGrant combined", err)
	if !created {
		t.Fatal("expected combined port grant to be created")
	}

	// Saved approvals lists it exactly once.
	listed := gateStore.ListGrants("chat-1")
	if len(listed) != 1 {
		t.Fatalf("ListGrants = %d, want 1", len(listed))
	}
	if listed[0].Predicate.Category != hitl.ApprovalGrantCategoryLocalPort {
		t.Fatalf("listed category = %q, want local_port", listed[0].Predicate.Category)
	}

	projectDir := t.TempDir()
	assertBoundaryPorts := func(t *testing.T, label, chatID, projectID string, wantListen bool, wantListenPorts []uint16, wantConnect bool, wantConnectPorts []uint16) {
		t.Helper()
		lOk, lPorts := listenRT.SessionPortsForProject(chatID, projectID)
		cOk, cPorts := loopbackRT.SessionPortsForProject(chatID, projectID)
		req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
			ProjectID:            projectID,
			Roots:                []string{projectDir},
			LocalListen:          lOk,
			LocalListenPorts:     lPorts,
			LoopbackConnect:      cOk,
			LoopbackConnectPorts: cPorts,
		})
		if req.LocalListen != wantListen || !slices.Equal(req.LocalListenPorts, wantListenPorts) {
			t.Fatalf("%s request listen = (%v, %v), want (%v, %v)", label, req.LocalListen, req.LocalListenPorts, wantListen, wantListenPorts)
		}
		if req.LoopbackConnect != wantConnect || !slices.Equal(req.LoopbackConnectPorts, wantConnectPorts) {
			t.Fatalf("%s request connect = (%v, %v), want (%v, %v)", label, req.LoopbackConnect, req.LoopbackConnectPorts, wantConnect, wantConnectPorts)
		}
		c, ok := confine.ConfinementFor(req, "launch")
		if !ok || c == nil {
			t.Fatalf("%s ConfinementFor unavailable", label)
		}
		if c.LocalListen != wantListen || !slices.Equal(c.LocalListenPorts, wantListenPorts) {
			t.Fatalf("%s boundary listen = (%v, %v), want (%v, %v)", label, c.LocalListen, c.LocalListenPorts, wantListen, wantListenPorts)
		}
		if c.LoopbackConnect != wantConnect || !slices.Equal(c.LoopbackConnectPorts, wantConnectPorts) {
			t.Fatalf("%s boundary connect = (%v, %v), want (%v, %v)", label, c.LoopbackConnect, c.LoopbackConnectPorts, wantConnect, wantConnectPorts)
		}
	}

	// Both boundary directions see port 8765 through ActionConfineRequest + ConfinementFor.
	assertBoundaryPorts(t, "combined before revoke", "chat-1", "proj-1", true, []uint16{8765}, true, []uint16{8765})

	// Revoking removes both directions at the boundary.
	revoked, err := gateStore.RevokeGrant(listed[0].ID)
	testutil.FailErr(t, "RevokeGrant", err)
	if !revoked {
		t.Fatal("expected RevokeGrant to return true")
	}
	assertBoundaryPorts(t, "combined after revoke", "chat-1", "proj-1", false, nil, false, nil)

	// Direction isolation at the boundary: listen-only grant refuses connect, and the reverse.
	listenOnly := hitl.ApprovalGrant{
		ID: "grant_listen_only", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-2", ProjectID: "proj-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "9001 (listen)", LocalPort: &hitl.LocalPort{Port: 9001, Listen: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "listening on local port 9001",
	}
	_, err = gateStore.ApplyGrant(listenOnly)
	testutil.FailErr(t, "ApplyGrant listen-only", err)
	assertBoundaryPorts(t, "listen-only grant", "chat-2", "proj-1", true, []uint16{9001}, false, nil)

	connectOnly := hitl.ApprovalGrant{
		ID: "grant_connect_only", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-3", ProjectID: "proj-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "9002 (connect)", LocalPort: &hitl.LocalPort{Port: 9002, Connect: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "connecting to local port 9002",
	}
	_, err = gateStore.ApplyGrant(connectOnly)
	testutil.FailErr(t, "ApplyGrant connect-only", err)
	assertBoundaryPorts(t, "connect-only grant", "chat-3", "proj-1", false, nil, true, []uint16{9002})

	// Auto-grant route (ApprovalsDisabled) installs one grant in the gate store,
	// Saved approvals lists it once, and revoking removes both directions at the boundary.
	autoBroker := &LocalNetworkCheckpointBroker{
		Store:             testutil.StandaloneChats{},
		Listen:            listenRT,
		Loopback:          loopbackRT,
		Authority:         gateStore,
		ApprovalsDisabled: func(string) bool { return true },
	}
	autoRes, err := autoBroker.AwaitCombined(t.Context(), tools.LocalNetworkAsk{
		SessionID:    "chat-auto",
		ProjectID:    "proj-1",
		ProjectDir:   projectDir,
		ToolCallID:   "call-auto",
		ListenPorts:  []uint16{7000},
		ConnectPorts: []uint16{7000},
	})
	testutil.FailErr(t, "AwaitCombined auto-grant", err)
	if !autoRes.Authorized {
		t.Fatal("auto-grant combined ask was not authorized")
	}
	autoListed := gateStore.ListGrants("chat-auto")
	if len(autoListed) != 1 {
		t.Fatalf("auto-grant ListGrants = %d, want 1", len(autoListed))
	}
	// ApprovalsDisabled installs one any-port listen+connect grant.
	assertBoundaryPorts(t, "auto-grant before revoke", "chat-auto", "proj-1", true, nil, true, nil)
	revokedAuto, err := gateStore.RevokeGrant(autoListed[0].ID)
	testutil.FailErr(t, "RevokeGrant auto", err)
	if !revokedAuto {
		t.Fatal("expected auto-grant revoke to return true")
	}
	assertBoundaryPorts(t, "auto-grant after revoke", "chat-auto", "proj-1", false, nil, false, nil)
}

type brokerChats struct {
	worker *api.Session
	err    error
}

func (c brokerChats) Get(_ context.Context, id string) (*api.Session, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.worker != nil && c.worker.ID == id {
		return c.worker, nil
	}
	return &api.Session{ID: id}, nil
}

func TestListenGrantNeedsTheWorkersStoredChat(t *testing.T) {
	b := newPortBrokers(gate.PostureLight, fixedProvenance{})
	ask := tools.LocalListenAsk{SessionID: "nested", ParentSessionID: "worker", ProjectDir: "/tmp/proj", Ports: []uint16{8123}}
	unread := errors.New("session unreadable")
	b.network.Store = brokerChats{err: unread}
	if result, err := b.listen.Await(t.Context(), ask); !errors.Is(err, unread) || result.Authorized || result.Raised {
		t.Fatalf("unidentified chat: %+v, %v", result, err)
	}
	for _, id := range []string{"nested", "worker", "chat"} {
		if ok, _ := b.listenRT.SessionPortsForProject(id, ""); ok {
			t.Fatalf("grant recorded under %q while the chat was unknown", id)
		}
	}
	b.network.Store = brokerChats{worker: &api.Session{ID: "nested", ParentSessionID: "worker", RootSessionID: "chat"}}
	result, err := b.listen.Await(t.Context(), ask)
	testutil.FailErr(t, "listen in the known chat", err)
	if !result.Authorized || result.Raised {
		t.Fatalf("known chat: %+v", result)
	}
	for _, id := range []string{"nested", "worker", "chat"} {
		if ok, _ := b.listenRT.SessionPortsForProject(id, ""); ok != (id == "chat") {
			t.Fatalf("grant under %q: %v", id, ok)
		}
	}
}
