package confine

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newTestBroker() *egressBrokerT {
	return &egressBrokerT{
		waiters:       map[string][]chan bool{},
		tokens:        map[string]EgressCommand{},
		egress:        map[string][]EgressHost{},
		egressOmitted: map[string]int{},
		loopback:      map[string]func(uint16) bool{},
		lineages:      map[string]EgressCommand{},
		lineageSeq:    map[string]uint64{},
	}
}

// forgetEgressSessionOnCleanup releases the session's cached verdicts from the
// package broker the way a session end does, so a repeated run asks again.
func forgetEgressSessionOnCleanup(t *testing.T, sessionID string) {
	t.Helper()
	t.Cleanup(func() { ForgetEgressSession(sessionID) })
}

func decideHTTPConnect(b *egressBrokerT, ctx context.Context, token, host string) bool {
	ep, err := egressproxy.ParseHTTPEndpoint(host, egressproxy.TransportHTTPConnect)
	if err != nil {
		return false
	}
	return b.decideEndpoint(ctx, token, ep)
}

func TestBrokerDeniesAttributedDialWithoutResolver(t *testing.T) {
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1", ToolCallID: "tc-1"}
	if decideHTTPConnect(b, context.Background(), "tok", "example.com") {
		t.Fatal("missing approval wiring must not authorize an attributed dial")
	}
}

func TestBrokerAutoAllowsUnattributedCommand(t *testing.T) {
	b := newTestBroker()
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		return false
	}
	// Unattributed broker probes have no approval subject.
	if !decideHTTPConnect(b, context.Background(), "unknown", "example.com") {
		t.Fatal("an unattributed connection must auto-allow")
	}
}

func TestBrokerResolvesPerSessionAndCaches(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	SetEgressPosture(PostureAsk) // the approval card only fires under Ask
	defer SetEgressPosture(PostureObserve)
	asks := 0
	b.resolver = func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		asks++
		return ep.Host == "ok.test" // approve only ok.test
	}
	if !decideHTTPConnect(b, context.Background(), "tok", "ok.test") {
		t.Fatal("ok.test should be allowed after the resolver approves")
	}
	if decideHTTPConnect(b, context.Background(), "tok", "evil.test") {
		t.Fatal("evil.test should be denied after the resolver rejects")
	}
	// Verdicts are cached per session: a second decision does not re-prompt.
	asks = 0
	if !decideHTTPConnect(b, context.Background(), "tok", "ok.test") {
		t.Fatal("cached ok.test should still allow")
	}
	if asks != 0 {
		t.Fatalf("cached host must not re-prompt, got %d asks", asks)
	}
}

func TestBrokerRecordsEgressPerCommand(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool { return true }
	defer SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, host string) EgressRuleResult {
		if host == "blocked.test" {
			return EgressRuleResult{Effect: EgressRuleDeny, Pattern: "blocked.test"}
		}
		return EgressRuleResult{}
	})()

	decideHTTPConnect(b, context.Background(), "tok", "github.com")   // auto-allow → recorded allowed
	decideHTTPConnect(b, context.Background(), "tok", "github.com")   // duplicate → not re-recorded
	decideHTTPConnect(b, context.Background(), "tok", "blocked.test") // rule-denied → recorded blocked
	decideHTTPConnect(b, context.Background(), "ghost", "x.test")     // unattributed → not recorded

	got := b.egress["tok"]
	if len(got) != 2 {
		t.Fatalf("expected 2 unique hosts for the command, got %+v", got)
	}
	if got[0].Host != "github.com" || !got[0].Allowed {
		t.Fatalf("github.com should be recorded allowed, got %+v", got[0])
	}
	if got[0].Port != 443 || got[0].Transport != string(egressproxy.TransportHTTPConnect) || got[0].Attempts != 2 {
		t.Fatalf("github.com endpoint accounting incomplete: %+v", got[0])
	}
	if got[1].Host != "blocked.test" || got[1].Allowed {
		t.Fatalf("blocked.test should be recorded blocked, got %+v", got[1])
	}
	if len(b.egress["ghost"]) != 0 {
		t.Fatal("an unattributed connection must not be recorded")
	}
}

func TestActionLeaseBindsOnceAndDrainsOnClose(t *testing.T) {
	_, err := StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start egress broker", err)
	t.Cleanup(func() { testutil.FailErr(t, "stop egress broker", StopEgressBroker()) })
	c := &Confinement{Network: NetworkProxyOnly}
	lease, err := BindAction(c, EgressCommand{SessionID: "s", ProjectID: "p"})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	t.Cleanup(func() { lease.Close(t.Context()) })
	if !EgressBound(c) {
		t.Fatal("lease must be live before launch")
	}
	if c.LineageID == "" {
		t.Fatal("a bound action must carry a lineage identity")
	}
	if _, err := BindAction(c, EgressCommand{SessionID: "other"}); err == nil {
		t.Fatal("one boundary bound to two actions")
	}

	other := &Confinement{Network: NetworkProxyOnly}
	otherLease, err := BindAction(other, EgressCommand{SessionID: "other", ProjectID: "p"})
	if err != nil {
		t.Fatalf("bind other action: %v", err)
	}
	t.Cleanup(func() { otherLease.Close(t.Context()) })
	if other.LineageID == c.LineageID {
		t.Fatal("two actions shared one lineage identity")
	}
	// One front door serves both; identity is the caller, not the address.
	if c.ProxyAddr != other.ProxyAddr || c.SocksProxyAddr != other.SocksProxyAddr {
		t.Fatalf("actions received different broker addresses: %q vs %q", c.ProxyAddr, other.ProxyAddr)
	}

	egressBroker.observeEndpoint(c.LineageID, egressproxy.Endpoint{
		Host: "registry.npmjs.org", Port: 443, Transport: egressproxy.TransportHTTPConnect,
	}, true, nil)
	for i := range maxEgressEndpointsPerCommand {
		egressBroker.observeEndpoint(c.LineageID, egressproxy.Endpoint{Host: fmt.Sprintf("host-%d.example", i)}, true, nil)
	}
	running := lease.HostsOmitted()
	got := lease.Close(t.Context())
	if len(got) != maxEgressEndpointsPerCommand || got[0].Host != "registry.npmjs.org" || running != 1 || lease.HostsOmitted() != 1 {
		t.Fatalf("close should return the recorded hosts and the one it could not name, got %+v, %d then %d omitted", got, running, lease.HostsOmitted())
	}
	if EgressBound(c) {
		t.Fatal("closed lease remained live")
	}
	if again := lease.Close(t.Context()); !slices.Equal(again, got) {
		t.Fatalf("idempotent close lost observations: %+v", again)
	}
}

func TestEndpointObservationsAreBoundedAndStillAggregateKnownEndpoint(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	for i := range maxEgressEndpointsPerCommand + 1 {
		b.observeEndpoint("tok", egressproxy.Endpoint{
			Host:      fmt.Sprintf("host-%d.example", i),
			Port:      443,
			Transport: egressproxy.TransportHTTPConnect,
		}, true, nil)
	}
	if got := len(b.egress["tok"]); got != maxEgressEndpointsPerCommand {
		t.Fatalf("observations=%d want %d", got, maxEgressEndpointsPerCommand)
	}
	b.observeEndpoint("tok", egressproxy.Endpoint{
		Host:      "host-0.example",
		Port:      443,
		Transport: egressproxy.TransportHTTPConnect,
	}, true, nil)
	if b.egress["tok"][0].Attempts != 2 {
		t.Fatalf("known endpoint did not aggregate at cap: %+v", b.egress["tok"][0])
	}
}

func TestHTTPObservationsPreservePortTransportAndAttempts(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	request := egressproxy.Endpoint{Host: "api.example", Port: 8080, Transport: egressproxy.TransportHTTPRequest}
	connect := egressproxy.Endpoint{Host: "api.example", Port: 443, Transport: egressproxy.TransportHTTPConnect}
	b.observeEndpoint("tok", request, true, nil)
	b.observeEndpoint("tok", request, true, nil)
	b.observeEndpoint("tok", connect, false, nil)
	got := b.egress["tok"]
	if len(got) != 2 {
		t.Fatalf("observations=%+v", got)
	}
	if got[0].Port != 8080 || got[0].Transport != string(egressproxy.TransportHTTPRequest) || got[0].Attempts != 2 {
		t.Fatalf("HTTP request observation=%+v", got[0])
	}
	if got[1].Port != 443 || got[1].Transport != string(egressproxy.TransportHTTPConnect) || got[1].Attempts != 1 {
		t.Fatalf("HTTP CONNECT observation=%+v", got[1])
	}
}

func TestHTTPObservationsKeepMethodAndPathDistinct(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	health := egressproxy.Endpoint{
		Host: "api.example", Port: 80, Transport: egressproxy.TransportHTTPRequest,
		RequestMethod: http.MethodGet, RequestPath: "/health",
	}
	deployGet := egressproxy.Endpoint{
		Host: "api.example", Port: 80, Transport: egressproxy.TransportHTTPRequest,
		RequestMethod: http.MethodGet, RequestPath: "/deploy",
	}
	deploy := egressproxy.Endpoint{
		Host: "api.example", Port: 80, Transport: egressproxy.TransportHTTPRequest,
		RequestMethod: http.MethodPost, RequestPath: "/deploy",
	}
	b.observeEndpoint("tok", health, true, nil)
	b.observeEndpoint("tok", deployGet, true, nil)
	b.observeEndpoint("tok", deploy, true, nil)
	b.reportHTTPOutcome("tok", deploy, http.StatusAccepted, nil)

	got := b.egress["tok"]
	if len(got) != 3 {
		t.Fatalf("observations = %+v", got)
	}
	if got[0].RequestMethod != http.MethodGet || got[0].RequestPath != "/health" || got[0].Outcome != "" {
		t.Fatalf("health observation = %+v", got[0])
	}
	if got[1].RequestMethod != http.MethodGet || got[1].RequestPath != "/deploy" || got[1].Outcome != "" {
		t.Fatalf("GET deploy observation = %+v", got[1])
	}
	if got[2].RequestMethod != http.MethodPost || got[2].RequestPath != "/deploy" ||
		got[2].ResponseStatus != http.StatusAccepted || got[2].Outcome != "response_received" {
		t.Fatalf("POST deploy observation = %+v", got[2])
	}
}

// Whatever the order of the replies, the shown one is the latest attempt's,
// with nothing left of an earlier one.
func TestTheLatestAttemptsReplyIsShownWhole(t *testing.T) {
	request := egressproxy.Endpoint{Host: "api.example", Port: 80, Transport: egressproxy.TransportHTTPRequest, RequestMethod: http.MethodGet, RequestPath: "/"}
	replies := map[string]func(*egressBrokerT, egressproxy.Endpoint){
		"error": func(b *egressBrokerT, ep egressproxy.Endpoint) {
			b.reportHTTPOutcome("tok", ep, http.StatusInternalServerError, nil)
		},
		"answer":  func(b *egressBrokerT, ep egressproxy.Endpoint) { b.reportHTTPOutcome("tok", ep, http.StatusOK, nil) },
		"no dial": func(b *egressBrokerT, ep egressproxy.Endpoint) { b.reportDialOutcome("tok", ep, syscall.ECONNREFUSED) },
	}
	want := map[string]EgressHost{
		"error":   {ResponseStatus: http.StatusInternalServerError, Outcome: "response_received"},
		"answer":  {ResponseStatus: http.StatusOK, Outcome: "response_received"},
		"no dial": {Outcome: "connect_failed", DialError: "connection refused"},
	}
	for first := range replies {
		for second := range replies {
			for _, laterFirst := range []bool{false, true} {
				b := newTestBroker()
				b.tokens["tok"] = EgressCommand{SessionID: "s1"}
				b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool { return true }
				earlier, later := request, request
				earlier.Attempt = b.decideEndpointDecision(t.Context(), "tok", request).Attempt
				later.Attempt = b.decideEndpointDecision(t.Context(), "tok", request).Attempt
				if earlier.Attempt == 0 || later.Attempt <= earlier.Attempt {
					t.Fatalf("decideEndpointDecision attempts = (%d, %d), want increasing non-zero IDs", earlier.Attempt, later.Attempt)
				}
				if laterFirst {
					replies[second](b, later)
					replies[first](b, earlier)
				} else {
					replies[first](b, earlier)
					replies[second](b, later)
				}
				got := b.egress["tok"][0]
				if got.Attempts != 2 || got.ResponseStatus != want[second].ResponseStatus || got.Outcome != want[second].Outcome || got.DialError != want[second].DialError {
					t.Errorf("%s then %s, later reply first %t: %+v", first, second, laterFirst, got)
				}
			}
		}
	}
}

func TestDecideAttributedHostAsksAndCaches(t *testing.T) {
	SetEgressPosture(PostureAsk)
	defer SetEgressPosture(PostureObserve)
	forgetEgressSessionOnCleanup(t, "web-sess")
	asks := 0
	release := SetEgressResolver(func(_ context.Context, cmd EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		asks++
		if cmd.SessionID != "web-sess" || ep.Host != "provider.test" {
			t.Fatalf("unexpected ask %+v %s", cmd, ep.Host)
		}
		return true
	})
	defer func() {
		if err := release(t.Context()); err != nil {
			t.Errorf("release egress resolver: %v", err)
		}
	}()

	cmd := EgressCommand{SessionID: "web-sess", ToolCallID: "tc"}
	if !DecideAttributedHTTPRequest(context.Background(), cmd, "provider.test", "", "") {
		t.Fatal("approve should allow")
	}
	asks = 0
	if !DecideAttributedHTTPRequest(context.Background(), cmd, "provider.test", "", "") {
		t.Fatal("cached allow")
	}
	if asks != 0 {
		t.Fatalf("must not re-ask cached host, got %d", asks)
	}
	if !DecideAttributedHTTPRequest(context.Background(), EgressCommand{SessionID: "web-sess", ToolCallID: "tc-2"}, "provider.test", "", "") {
		t.Fatal("second action should allow after its own approval")
	}
	if asks != 1 {
		t.Fatalf("current-action approval leaked across actions: asks=%d want 1", asks)
	}
}

func TestDecideAttributedHostRejectsMalformedEndpoint(t *testing.T) {
	cmd := EgressCommand{SessionID: "sess", ToolCallID: "call"}
	if DecideAttributedHTTPRequest(context.Background(), cmd, "bad\n.example", "", "") {
		t.Fatal("malformed attributed endpoint must fail closed")
	}
}

func TestBrokerRuleEvaluatorSeparatesDenyAndAsk(t *testing.T) {
	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	var cited *EgressUserRule
	b.resolver = func(_ context.Context, cmd EgressCommand, _ egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		cited = cmd.UserRule
		return true
	}
	defer SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, host string) EgressRuleResult {
		switch host {
		case "asked.test":
			return EgressRuleResult{Effect: EgressRuleAsk, Pattern: "asked.test"}
		case "blocked.test":
			return EgressRuleResult{Effect: EgressRuleDeny, Pattern: "blocked.test"}
		default:
			return EgressRuleResult{}
		}
	})()

	if !decideHTTPConnect(b, context.Background(), "tok", "asked.test") {
		t.Fatal("an ask policy should proceed after approval")
	}
	if cited == nil || cited.Pattern != "asked.test" || cited.Subject != "asked.test" {
		t.Fatalf("ask rule citation = %+v", cited)
	}
	if decideHTTPConnect(b, context.Background(), "tok", "blocked.test") {
		t.Fatal("a rule-denied host should deny without prompting")
	}
}

// stubEgressDetection reports a fixed citation.
type stubEgressDetection struct {
	match EgressDetectionCitation
	ok    bool
}

func (s stubEgressDetection) Match(EgressDetectionObservation) (EgressDetectionCitation, bool) {
	return s.match, s.ok
}

func (s stubEgressDetection) Escalates(match EgressDetectionCitation, posture gate.Posture) bool {
	switch posture {
	case "light":
		return match.Level == "critical"
	case "balanced":
		return match.Level == "high" || match.Level == "critical"
	case "strict":
		return match.Level == "medium" || match.Level == "high" || match.Level == "critical"
	default:
		return false
	}
}

func TestDetectionHoldsConnectUnderObserve(t *testing.T) {
	SetEgressPosture(PostureObserve)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return gate.PostureBalanced })
	t.Cleanup(func() { SetDetectionApprovalPosture(nil) })
	SetEgressDetectionSource(stubEgressDetection{
		ok: true,
		match: EgressDetectionCitation{
			PackID: "egress-providers", RuleID: "r1", RuleTitle: "iam", Level: "critical",
		},
	})
	t.Cleanup(func() { SetEgressDetectionSource(nil) })

	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	var gotDet *EgressDetectionCitation
	b.resolver = func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, det *EgressDetectionCitation) bool {
		gotDet = det
		return ep.Host == "iam.amazonaws.com"
	}
	if !decideHTTPConnect(b, context.Background(), "tok", "iam.amazonaws.com") {
		t.Fatal("allow verdict should open CONNECT")
	}
	if gotDet == nil || gotDet.Level != "critical" {
		t.Fatalf("detection=%+v", gotDet)
	}
	if observed := b.egress["tok"]; len(observed) != 1 || observed[0].Detection == nil || observed[0].Detection.RuleID != "r1" {
		t.Fatalf("observation does not name the rule that held it: %+v", observed)
	}
}

// verdictKeyFixtures returns one verdict key of every shape egressVerdictKey
// writes for the session and action, keyed by shape.
func verdictKeyFixtures(t *testing.T, sessionID, actionID string) map[string]string {
	t.Helper()
	cmd := EgressCommand{SessionID: sessionID, ToolCallID: actionID}
	ep := egressproxy.Endpoint{Transport: egressproxy.TransportHTTPConnect, Host: "api.example", Port: 443}
	declared := cmd
	declared.DeclaredHosts = NormalizeDeclaredHosts([]string{ep.Host})
	keys := map[string]string{
		"endpoint":  egressVerdictKey(cmd, actionID, ep, nil),
		"declared":  egressVerdictKey(declared, actionID, ep, nil),
		"detection": egressVerdictKey(cmd, actionID, ep, &EgressDetectionCitation{PackID: "p", RuleID: "r", Level: "high"}),
	}
	if len(keys) != len(verdictKeyKinds) {
		t.Fatalf("fixtures cover %d shapes, the broker releases %d", len(keys), len(verdictKeyKinds))
	}
	for kind, key := range keys {
		if !strings.HasPrefix(key, kind+"\x00"+sessionID+"\x00"+actionID+"\x00") {
			t.Fatalf("%s key %q does not start with its shape, session and action", kind, key)
		}
	}
	return keys
}

func TestForgetReleasesEveryVerdictShapeOfItsScopeOnly(t *testing.T) {
	t.Parallel()
	b := newTestBroker()
	ended := verdictKeyFixtures(t, "s1", "action-1")
	sibling := verdictKeyFixtures(t, "s1", "action-2")
	other := verdictKeyFixtures(t, "s2", "action-1")
	for _, keys := range []map[string]string{ended, sibling, other} {
		for _, key := range keys {
			b.verdict.Store(key, true)
		}
	}
	b.forgetActionLocked("s1", "action-1")
	for kind, key := range ended {
		if _, ok := b.verdict.Load(key); ok {
			t.Fatalf("%s verdict survived its action: %v", kind, b.verdict.Snapshot())
		}
	}
	for kind, key := range sibling {
		if _, ok := b.verdict.Load(key); !ok {
			t.Fatalf("%s verdict of another action was removed", kind)
		}
	}
	b.forgetSessionLocked("s1")
	for kind, key := range sibling {
		if _, ok := b.verdict.Load(key); ok {
			t.Fatalf("%s verdict survived its session: %v", kind, b.verdict.Snapshot())
		}
	}
	for kind, key := range other {
		if _, ok := b.verdict.Load(key); !ok {
			t.Fatalf("%s verdict of another session was removed", kind)
		}
	}
}

func TestDetectionCannotSoftenHostDeny(t *testing.T) {
	SetEgressPosture(PostureObserve)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return gate.PostureBalanced })
	t.Cleanup(func() { SetDetectionApprovalPosture(nil) })
	SetEgressDetectionSource(stubEgressDetection{
		ok: true, match: EgressDetectionCitation{PackID: "p", RuleID: "r", RuleTitle: "t", Level: "critical"},
	})
	t.Cleanup(func() { SetEgressDetectionSource(nil) })
	SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, host string) EgressRuleResult {
		if host == "evil.example" {
			return EgressRuleResult{Effect: EgressRuleDeny, Pattern: "evil.example"}
		}
		return EgressRuleResult{}
	})
	t.Cleanup(func() { SetEgressRuleEvaluator(nil) })

	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	asked := 0
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		asked++
		return true
	}
	if decideHTTPConnect(b, context.Background(), "tok", "evil.example") {
		t.Fatal("host deny must win")
	}
	if asked != 0 {
		t.Fatalf("asked=%d", asked)
	}
}

func TestHostAskPolicyCannotSkipDetectionHold(t *testing.T) {
	SetEgressPosture(PostureObserve)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return gate.PostureBalanced })
	t.Cleanup(func() { SetDetectionApprovalPosture(nil) })
	SetEgressDetectionSource(stubEgressDetection{
		ok: true, match: EgressDetectionCitation{PackID: "p", RuleID: "r", RuleTitle: "t", Level: "critical"},
	})
	t.Cleanup(func() { SetEgressDetectionSource(nil) })
	SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, host string) EgressRuleResult {
		if host == "ok.example" {
			return EgressRuleResult{Effect: EgressRuleAsk, Pattern: "ok.example"}
		}
		return EgressRuleResult{}
	})
	t.Cleanup(func() { SetEgressRuleEvaluator(nil) })

	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1"}
	asked := 0
	b.resolver = func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		asked++
		return true
	}
	if !decideHTTPConnect(b, context.Background(), "tok", "ok.example") {
		t.Fatal("approved detection hold should proceed")
	}
	if asked != 1 {
		t.Fatalf("asked=%d", asked)
	}
}

func TestCachedHostApprovalCannotSilenceDetection(t *testing.T) {
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return gate.PostureBalanced })
	t.Cleanup(func() { SetDetectionApprovalPosture(nil) })
	SetEgressDetectionSource(nil)
	t.Cleanup(func() { SetEgressDetectionSource(nil) })

	b := newTestBroker()
	b.tokens["ordinary"] = EgressCommand{SessionID: "s1", ToolCallID: "tc-1"}
	asked := 0
	b.resolver = func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		asked++
		return true
	}
	if !decideHTTPConnect(b, context.Background(), "ordinary", "registry.example") {
		t.Fatal("ordinary host approval should allow")
	}
	if asked != 1 {
		t.Fatalf("asked=%d", asked)
	}

	SetEgressDetectionSource(stubEgressDetection{
		ok: true, match: EgressDetectionCitation{PackID: "p", RuleID: "r", RuleTitle: "t", Level: "critical"},
	})
	b.tokens["detected"] = EgressCommand{SessionID: "s1", ToolCallID: "tc-2"}
	if !decideHTTPConnect(b, context.Background(), "detected", "registry.example") {
		t.Fatal("detection approval should allow its exact action")
	}
	if asked != 2 {
		t.Fatalf("detection must bypass cached host approval: asked=%d", asked)
	}
}

func TestCoalesceSameHostWaiters(t *testing.T) {
	SetEgressPosture(PostureObserve)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return gate.PostureBalanced })
	t.Cleanup(func() { SetDetectionApprovalPosture(nil) })
	SetEgressDetectionSource(stubEgressDetection{
		ok: true, match: EgressDetectionCitation{PackID: "p", RuleID: "r", RuleTitle: "t", Level: "critical"},
	})
	t.Cleanup(func() { SetEgressDetectionSource(nil) })

	b := newTestBroker()
	b.tokens["tok"] = EgressCommand{SessionID: "s1", ToolCallID: "tc-1"}
	release := make(chan struct{})
	var asked atomic.Int32
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		asked.Add(1)
		<-release
		return true
	}
	// parked reports whether one question is open with this many requests waiting behind it.
	parked := func(behind int) func() bool {
		return func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			waiting := slices.Collect(maps.Values(b.waiters))
			return len(waiting) == 1 && len(waiting[0]) == behind
		}
	}
	done := make(chan bool, 2)
	go func() { done <- decideHTTPConnect(b, context.Background(), "tok", "shared.example") }()
	testutil.WaitFor(t, "first request asks", parked(0))
	go func() { done <- decideHTTPConnect(b, context.Background(), "tok", "shared.example") }()
	testutil.WaitFor(t, "second request waits behind the first", parked(1))
	close(release)
	a1 := <-done
	a2 := <-done
	if !a1 || !a2 {
		t.Fatal("both waiters should allow")
	}
	if asked.Load() != 1 {
		t.Fatalf("asked=%d want 1", asked.Load())
	}
	b.tokens["another-action"] = EgressCommand{SessionID: "s1", ToolCallID: "tc-2"}
	if !decideHTTPConnect(b, context.Background(), "another-action", "shared.example") {
		t.Fatal("another exact action should allow after its own approval")
	}
	if asked.Load() != 2 {
		t.Fatalf("another action must ask independently: asked=%d", asked.Load())
	}
}

// A destination fan-out shares one ask through its normalized host-set digest.
func TestDeclaredHostsDigestIsOrderAndCaseStable(t *testing.T) {
	t.Parallel()
	a, countA := DeclaredHostsDigest([]string{"b.example", "A.example", "b.example"})
	b, countB := DeclaredHostsDigest([]string{"a.example", "B.EXAMPLE"})
	if a == "" || a != b {
		t.Fatalf("digest must ignore order, case, and duplicates: %q vs %q", a, b)
	}
	if countA != 2 || countB != 2 {
		t.Fatalf("counts = %d/%d want 2 (deduped)", countA, countB)
	}
	if empty, n := DeclaredHostsDigest(nil); empty != "" || n != 0 {
		t.Fatal("an empty set has no identity")
	}
}

// A redirect that moves an ordinary request to another port on the same host is
// another destination. The verdict cache answers one endpoint, so the second port
// asks for itself rather than riding the first port's answer.
func TestHTTPRequestVerdictIsScopedToThePort(t *testing.T) {
	SetEgressPosture(PostureAsk)
	defer SetEgressPosture(PostureObserve)
	forgetEgressSessionOnCleanup(t, "redirect-sess")
	var asked []uint16
	release := SetEgressResolver(func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		asked = append(asked, ep.Port)
		return true
	})
	defer func() {
		if err := release(t.Context()); err != nil {
			t.Errorf("release egress resolver: %v", err)
		}
	}()

	cmd := EgressCommand{SessionID: "redirect-sess", ToolCallID: "tc-redirect"}
	for _, hostport := range []string{"api.test:80", "api.test:8443", "api.test:80"} {
		if !DecideAttributedHTTPRequest(context.Background(), cmd, hostport, http.MethodGet, "/v1") {
			t.Fatalf("approved request to %s was refused", hostport)
		}
	}
	if len(asked) != 2 || asked[0] != 80 || asked[1] != 8443 {
		t.Fatalf("asked ports = %v, want one ask per port and a cache hit on the repeat", asked)
	}
}

func TestEgressPolicyReleasePreservesReplacementDeny(t *testing.T) {
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	oldRelease := SetEgressRuleEvaluator(func(context.Context, EgressCommand, string) EgressRuleResult {
		return EgressRuleResult{Effect: EgressRuleAsk, Pattern: "old-policy"}
	})
	currentRelease := SetEgressRuleEvaluator(func(context.Context, EgressCommand, string) EgressRuleResult {
		return EgressRuleResult{Effect: EgressRuleDeny, Pattern: "current-policy"}
	})
	defer oldRelease()
	defer currentRelease()
	oldRelease()
	oldRelease()
	broker := newTestBroker()
	broker.tokens["owner-token"] = EgressCommand{SessionID: "owner-session"}
	asked := false
	broker.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		asked = true
		return true
	}
	if decideHTTPConnect(broker, t.Context(), "owner-token", "blocked.test") || asked {
		t.Fatal("releasing the old host bypassed the current authored deny")
	}
	currentRelease()
	if !decideHTTPConnect(broker, t.Context(), "owner-token", "after-release.test") || !asked {
		t.Fatal("released policy retained a stale authored deny")
	}
}

func TestEgressResolverNilClearsHookWithoutOwningLaterResolver(t *testing.T) {
	hasResolver := func() bool {
		egressBroker.mu.Lock()
		defer egressBroker.mu.Unlock()
		return egressBroker.resolver != nil
	}
	allow := func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		return true
	}
	install := func(fn EgressResolver) func(context.Context) error {
		release := SetEgressResolver(fn)
		t.Cleanup(func() { testutil.FailErr(t, "clean up resolver registration", release(context.Background())) })
		return release
	}
	oldRelease := install(allow)
	if !hasResolver() {
		t.Fatal("active approval hook was not reported")
	}
	clearRelease := install(nil)
	if hasResolver() {
		t.Fatal("clearing the approval hook left an active resolver")
	}
	currentRelease := install(allow)
	testutil.FailErr(t, "drain old resolver", oldRelease(t.Context()))
	testutil.FailErr(t, "drain clear registration", clearRelease(t.Context()))
	if !hasResolver() {
		t.Fatal("draining earlier registrations cleared the replacement")
	}
	testutil.FailErr(t, "drain current resolver", currentRelease(t.Context()))
	if hasResolver() {
		t.Fatal("draining the current registration left an active resolver")
	}
}

func TestEgressResolverReleasePreservesReplacementAndDrainsApproval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	oldRelease := SetEgressResolver(func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		t.Error("released resolver received a dial")
		return false
	})
	entered, canceled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	allowFinish := sync.OnceFunc(func() { close(finish) })
	defer allowFinish()
	currentRelease := SetEgressResolver(func(ctx context.Context, _ EgressCommand, _ egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-finish
		return true
	})
	t.Cleanup(func() {
		if err := currentRelease(context.Background()); err != nil {
			t.Errorf("cleanup approval resolver: %v", err)
		}
	})
	if err := oldRelease(ctx); err != nil {
		t.Fatalf("release old resolver: %v", err)
	}
	egressBroker.mu.Lock()
	copied := egressBroker.resolver
	egressBroker.mu.Unlock()
	dial := make(chan bool, 1)
	go func() {
		dial <- DecideAttributedHTTPRequest(ctx, EgressCommand{SessionID: "resolver-owner"}, "approval.test", "", "")
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("approval did not enter current resolver")
	}
	drained := make(chan error, 1)
	go func() { drained <- currentRelease(ctx) }()
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("release did not cancel active approval")
	}
	select {
	case err := <-drained:
		t.Fatalf("release returned before active approval finished: %v", err)
	default:
	}
	if copied(t.Context(), EgressCommand{}, egressproxy.Endpoint{}, nil) {
		t.Fatal("copied callback admitted while owner was draining")
	}
	allowFinish()
	if err := <-drained; err != nil {
		t.Fatalf("drain current approval: %v", err)
	}
	if <-dial {
		t.Fatal("canceled approval authorized its dial")
	}
	if copied(t.Context(), EgressCommand{}, egressproxy.Endpoint{}, nil) {
		t.Fatal("copied callback authorized after owner close")
	}
	if DecideAttributedHTTPRequest(t.Context(), EgressCommand{SessionID: "closed-resolver"}, "after-close.test", "", "") {
		t.Fatal("closed resolver authorized a new dial")
	}
	if err := currentRelease(t.Context()); err != nil {
		t.Fatalf("repeat resolver release: %v", err)
	}
}

func TestApplyDarwinXcrunCacheEnv(t *testing.T) {
	envValue := func(entries []string, key string) (string, bool) {
		for _, entry := range entries {
			if k, v, ok := strings.Cut(entry, "="); ok && k == key {
				return v, true
			}
		}
		return "", false
	}

	scratch := t.TempDir()
	cache := t.TempDir()
	wantScratch := filepath.Join(fspath.CanonicalPath(scratch), "xcrun_db")
	wantCache := filepath.Join(fspath.CanonicalPath(cache), "paintedwolf-xcrun_db")

	gotScratch := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{
		Workspaces: WorkspaceRoots{SessionScratch: scratch},
	}, cache)
	if got, ok := envValue(gotScratch, "xcrun_db"); !ok || got != wantScratch {
		t.Fatalf("valid scratch: xcrun_db=%q (ok=%v), want %q", got, ok, wantScratch)
	}

	gotCache := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{}, cache)
	if got, ok := envValue(gotCache, "xcrun_db"); !ok || got != wantCache {
		t.Fatalf("cache fallback: xcrun_db=%q (ok=%v), want %q", got, ok, wantCache)
	}

	gotRelative := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{
		Workspaces: WorkspaceRoots{SessionScratch: "relative/scratch"},
	}, cache)
	if got, ok := envValue(gotRelative, "xcrun_db"); !ok || got != wantCache {
		t.Fatalf("relative scratch: xcrun_db=%q (ok=%v), want %q", got, ok, wantCache)
	}

	loopDir := t.TempDir()
	loopA := filepath.Join(loopDir, "a")
	loopB := filepath.Join(loopDir, "b")
	testutil.FailErr(t, "create symlink loop a->b", os.Symlink(loopB, loopA))
	testutil.FailErr(t, "create symlink loop b->a", os.Symlink(loopA, loopB))
	gotLoop := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{
		Workspaces: WorkspaceRoots{SessionScratch: loopA},
	}, cache)
	if got, ok := envValue(gotLoop, "xcrun_db"); !ok || got != wantCache {
		t.Fatalf("symlink loop scratch: xcrun_db=%q (ok=%v), want %q", got, ok, wantCache)
	}

	gotEmpty := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{
		Workspaces: WorkspaceRoots{SessionScratch: "   "},
	}, "relative/cache")
	if got, ok := envValue(gotEmpty, "xcrun_db"); ok {
		t.Fatalf("no usable root should omit xcrun_db, got %q", got)
	}

	gotExplicit := applyDarwinXcrunCacheEnv([]string{"PATH=/bin", "xcrun_db=/custom/xcrun_db"}, Confinement{
		Workspaces: WorkspaceRoots{SessionScratch: scratch},
	}, cache)
	if got, ok := envValue(gotExplicit, "xcrun_db"); !ok || got != "/custom/xcrun_db" {
		t.Fatalf("explicit xcrun_db=%q (ok=%v), want /custom/xcrun_db", got, ok)
	}

	gotHost := applyDarwinXcrunCacheEnv([]string{"PATH=/bin"}, Confinement{
		HostExecution: true,
		Workspaces:    WorkspaceRoots{SessionScratch: scratch},
	}, cache)
	if got, ok := envValue(gotHost, "xcrun_db"); ok {
		t.Fatalf("host execution should omit xcrun_db, got %q", got)
	}

	if got := canonicalAbsRoot(""); got != "" {
		t.Fatalf("blank root = %q, want empty", got)
	}
	if got := canonicalAbsRoot(loopA); got != "" {
		t.Fatalf("symlink loop root = %q, want empty", got)
	}
	if got := darwinXcrunDBPath(Confinement{}, ""); got != "" {
		t.Fatalf("empty darwinXcrunDBPath = %q, want empty", got)
	}
}

// A root below an aliased directory is registered under both spellings
// exactly when the platform declares the alias.
func TestWriteRootsFollowTheDeclaredPathAliases(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "state"))
	base := t.TempDir()
	target := filepath.Join(base, "target")
	testutil.FailErr(t, "create alias target", os.MkdirAll(filepath.Join(target, "project"), 0o755))
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "create alias link", os.Symlink(target, link))
	canonical := fspath.CanonicalPath(filepath.Join(target, "project"))
	viaLink := filepath.Join(link, "project")
	alias := pathAlias{Link: link, Target: fspath.CanonicalPath(target)}
	for _, aliases := range [][]pathAlias{nil, {alias}} {
		roots, err := filesystemRoots([]string{viaLink}, nil, "", nil, aliases)
		testutil.FailErr(t, "admit write roots", err)
		if !slices.Contains(roots, canonical) {
			t.Fatalf("aliases %v: canonical root missing from %v", aliases, roots)
		}
		if got, want := slices.Contains(roots, viaLink), slices.Contains(aliases, alias); got != want {
			t.Fatalf("aliases %v: link spelling registered %v, want %v (%v)", aliases, got, want, roots)
		}
	}
}

// The xcrun cache moves into the session scratch only where the platform
// declares the cache.
func TestXcrunCacheFollowsThePlatformRealization(t *testing.T) {
	scratch := t.TempDir()
	c := Confinement{Workspaces: WorkspaceRoots{SessionScratch: scratch}}
	base := []string{"PATH=/bin"}
	for _, platform := range []realization{{}, {xcrunCache: true}, platformRealization} {
		env := withXcrunCacheEnv(base, c, platform)
		moved := slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "xcrun_db=") })
		if moved != platform.xcrunCache {
			t.Fatalf("xcrun cache %v moved %v: %q", platform.xcrunCache, moved, env)
		}
	}
}

// A dial that waits on a person reports the wait to what runs the process,
// though it reaches the host outside that work, and only to that.
func TestADialsWaitOnAPersonReachesItsLauncher(t *testing.T) {
	_, err := StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start egress broker", err)
	t.Cleanup(func() { testutil.FailErr(t, "stop egress broker", StopEgressBroker()) })
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	drain := SetEgressResolver(func(ctx context.Context, _ EgressCommand, _ egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		personwait.Begin(ctx)()
		return true
	})
	t.Cleanup(func() { testutil.FailErr(t, "release egress resolver", drain(context.WithoutCancel(t.Context()))) })

	waits := map[string]*launcherWaits{}
	actions := map[string]string{}
	for _, name := range []string{"first", "second"} {
		boundary := &Confinement{Network: NetworkProxyOnly}
		lease, err := BindAction(boundary, EgressCommand{SessionID: "s", ProjectID: "p", ToolCallID: name})
		testutil.FailErr(t, "bind action", err)
		t.Cleanup(func() { lease.Close(context.WithoutCancel(t.Context())) })
		waits[name] = &launcherWaits{}
		lease.ReportPersonWaits(personwait.WithObserver(t.Context(), waits[name]))
		actions[name] = boundary.LineageID
	}
	if !decideHTTPConnect(egressBroker, t.Context(), actions["first"], "example.com") {
		t.Fatal("the approved dial was refused")
	}
	if waits["first"].begun != 1 || waits["first"].open != 0 || waits["second"].begun != 0 {
		t.Fatalf("reported waits: first %+v, second %+v", *waits["first"], *waits["second"])
	}
}

type launcherWaits struct{ begun, open int }

func (w *launcherWaits) BeginHumanWait() func() {
	w.begun++
	w.open++
	return func() { w.open-- }
}
