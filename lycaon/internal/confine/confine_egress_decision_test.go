package confine

import (
	"context"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/hosttest"
)

func withRule(t *testing.T, effect EgressRuleEffect, host string) {
	t.Helper()
	release := SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, dest hostscope.Host) EgressRuleResult {
		h := dest.String()
		if h == host {
			return EgressRuleResult{Effect: effect, Pattern: host}
		}
		return EgressRuleResult{}
	})
	t.Cleanup(release)
}

// Every dial nothing decided is the gate's, under every confinement posture
// and whatever the chat has read: a fresh chat is not exempt.
func TestUndecidedDialsReachTheGate(t *testing.T) {
	for _, posture := range []EgressPosture{PostureObserve, PostureAsk} {
		SetEgressPosture(posture)
		t.Cleanup(func() { SetEgressPosture(PostureObserve) })
		b := newTestBroker()
		var reached []string
		b.resolver = func(_ context.Context, _ EgressCommand, ep egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
			reached = append(reached, ep.Host.String())
			return true
		}
		cmd := EgressCommand{SessionID: "s1", ToolCallID: "a1", DeclaredHosts: []string{"declared.example"}}
		for _, host := range []string{"paste.example", "declared.example"} {
			ep := egressproxy.Endpoint{Host: hosttest.Host(host), Transport: egressproxy.TransportHTTPRequest, Port: 443}
			if !b.decideAttributedEndpoint(context.Background(), cmd, ep) {
				t.Fatalf("%v: the gate allowed %s, so the dial proceeds", posture, host)
			}
		}
		if len(reached) != 2 {
			t.Fatalf("%v: gate saw %v, want both destinations", posture, reached)
		}
	}
}

// An authored deny rule refuses before review.
func TestAuthoredDenyDecidesWithoutTheGate(t *testing.T) {
	withRule(t, EgressRuleDeny, "ruled.example")
	b := newTestBroker()
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		t.Fatal("an authored deny rule reached the gate")
		return true
	}
	ep := egressproxy.Endpoint{Host: hosttest.Host("ruled.example"), Transport: egressproxy.TransportHTTPRequest, Port: 443}
	if b.decideAttributedEndpoint(context.Background(), EgressCommand{SessionID: "s1", ToolCallID: "a1"}, ep) {
		t.Fatal("deny rule allowed the dial")
	}
}

// An ask rule hands the dial to the gate with its citation.
func TestAuthoredAskRuleReachesTheGateWithItsCitation(t *testing.T) {
	withRule(t, EgressRuleAsk, "asked.example")
	b := newTestBroker()
	var cited *EgressUserRule
	b.resolver = func(_ context.Context, cmd EgressCommand, _ egressproxy.Endpoint, _ *EgressDetectionCitation) bool {
		cited = cmd.UserRule
		return false
	}
	ep := egressproxy.Endpoint{Host: hosttest.Host("asked.example"), Transport: egressproxy.TransportHTTPRequest, Port: 443}
	if b.decideAttributedEndpoint(context.Background(), EgressCommand{SessionID: "s1", ToolCallID: "a1"}, ep) {
		t.Fatal("the gate refused, so the dial must not proceed")
	}
	if cited == nil || cited.Pattern != "asked.example" {
		t.Fatalf("gate saw rule %+v", cited)
	}
}

// A retrieval capability's dial is decided as the gate would decide it: below
// Strict quietly unless a rule asks; at Strict it reaches the gate, which
// confirms a first contact.
func TestRetrievalDialsFollowTheirContract(t *testing.T) {
	b := newTestBroker()
	reached := false
	b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
		reached = true
		return false
	}
	cmd := EgressCommand{SessionID: "s1", ToolCallID: "a1", ToolName: "fetch_url"}
	ep := egressproxy.Endpoint{Host: hosttest.Host("page.example"), Transport: egressproxy.TransportHTTPRequest, Port: 443}
	if !b.decideAttributedEndpoint(context.Background(), cmd, ep) || reached {
		t.Fatalf("a retrieval dial asked: reached %v", reached)
	}
	SetEgressPosture(PostureAsk)
	t.Cleanup(func() { SetEgressPosture(PostureObserve) })
	strict := cmd
	strict.ToolCallID = "a2"
	if b.decideAttributedEndpoint(context.Background(), strict, ep) || !reached {
		t.Fatal("a retrieval dial at Strict did not reach the gate")
	}
	SetEgressPosture(PostureObserve)
	reached = false
	asked := cmd
	asked.ToolCallID = "a3"
	withRule(t, EgressRuleAsk, "page.example")
	if b.decideAttributedEndpoint(context.Background(), asked, ep) || !reached {
		t.Fatal("an ask rule on a retrieval dial did not reach the gate")
	}
}

// Below Strict the confinement leaves a dial quiet only when a retrieval
// capability reaches a source. Every dial whose address the agent wrote is the
// gate's to decide, whichever tool makes it.
func TestAgentAuthoredAddressesReachTheGate(t *testing.T) {
	ep := egressproxy.Endpoint{Host: hosttest.Host("page.example"), Transport: egressproxy.TransportHTTPRequest, Port: 443}
	for name, tc := range map[string]struct {
		cmd         EgressCommand
		reachesGate bool
	}{
		"source reader, source address":   {cmd: EgressCommand{Image: "fetch_url"}},
		"web search":                      {cmd: EgressCommand{Image: "web_search"}},
		"MCP tool":                        {cmd: EgressCommand{ToolName: "mcp_acme_ship"}},
		"source reader, displayed link":   {cmd: EgressCommand{Image: "fetch_url", Origin: AddressDisplayed}, reachesGate: true},
		"source reader, authored address": {cmd: EgressCommand{Image: "fetch_url", Origin: AddressAuthored}, reachesGate: true},
		"request tool":                    {cmd: EgressCommand{Image: "http_request", ToolName: "http_request"}, reachesGate: true},
		"command":                         {cmd: EgressCommand{ToolName: "command", CommandLine: "curl https://page.example/"}, reachesGate: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBroker()
			reached := false
			b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
				reached = true
				return true
			}
			cmd := tc.cmd
			cmd.SessionID, cmd.ToolCallID = "s1", "a1"
			if !b.decideAttributedEndpoint(context.Background(), cmd, ep) {
				t.Fatal("the dial was refused")
			}
			if reached != tc.reachesGate {
				t.Fatalf("reached the gate = %v, want %v", reached, tc.reachesGate)
			}
		})
	}
}

// A host the agent named in a retrieval request, or one beneath it, reaches
// the gate; the request's other hosts stay its sources.
func TestNamedHostsReachTheGate(t *testing.T) {
	cmd := EgressCommand{SessionID: "s1", Image: "web_search", NamedHosts: []string{"named.example"}}
	for host, authored := range map[string]bool{
		"named.example":       true,
		"Named.Example":       true,
		"www.named.example":   true,
		"notnamed.example":    false,
		"example":             false,
		"named.example.other": false,
		"result.example":      false,
	} {
		t.Run(host, func(t *testing.T) {
			if got := cmd.OriginOf(host) == AddressAuthored; got != authored {
				t.Fatalf("authored = %v, want %v", got, authored)
			}
			b := newTestBroker()
			reached := false
			b.resolver = func(context.Context, EgressCommand, egressproxy.Endpoint, *EgressDetectionCitation) bool {
				reached = true
				return true
			}
			dial := cmd
			dial.ToolCallID = "call-" + host
			ep := egressproxy.Endpoint{Host: hosttest.Host(host), Transport: egressproxy.TransportHTTPRequest, Port: 443}
			if !b.decideAttributedEndpoint(context.Background(), dial, ep) {
				t.Fatal("the dial was refused")
			}
			if reached != authored {
				t.Fatalf("reached the gate = %v, want %v", reached, authored)
			}
		})
	}
}

func TestReducedPackageExecutionAllowsOnlyReviewedRegistryHosts(t *testing.T) {
	SetEgressRuleEvaluator(nil)
	SetEgressPosture(PostureObserve)
	t.Cleanup(func() {
		SetEgressRuleEvaluator(nil)
		SetEgressPosture(PostureObserve)
	})
	cmd := EgressCommand{
		SessionID: "session", DeclaredHosts: []string{"registry.npmjs.org"},
		ReducedPackageExecution: true,
	}
	registry := egressproxy.Endpoint{Host: hosttest.Host("registry.npmjs.org"), Port: 443, Transport: egressproxy.TransportHTTPConnect}
	if allow, decided, _, _, _ := egressBroker.ruleOrPosture(t.Context(), cmd, registry, "test"); !allow || !decided {
		t.Fatalf("reviewed registry decision = allow %v decided %v", allow, decided)
	}
	unknown := egressproxy.Endpoint{Host: hosttest.Host("collect.example"), Port: 443, Transport: egressproxy.TransportHTTPConnect}
	if allow, decided, reason, _, _ := egressBroker.ruleOrPosture(t.Context(), cmd, unknown, "test"); allow || !decided || reason != "package_destination_undeclared" {
		t.Fatalf("unreviewed host decision = allow %v decided %v reason %q", allow, decided, reason)
	}
}

func TestOwnedLoopbackObservationRequiresNarrowedActionAdmission(t *testing.T) {
	endpoint := netip.MustParseAddrPort("127.0.0.1:8123")
	observed := 0
	registration := &ownedLoopbackRegistration{observe: func(context.Context, EgressCommand, netip.AddrPort) (string, bool) {
		observed++
		return "actual-resource", true
	}}
	broker := newTestBroker()
	broker.ownedLoopback = registration
	broker.tokens["ordinary"] = EgressCommand{SessionID: "session"}
	broker.tokens["conditional"] = EgressCommand{SessionID: "session", OwnedLoopbackPorts: []uint16{8123}}
	if _, ok := broker.ownedLoopbackFor(t.Context(), "ordinary", endpoint); ok || observed != 0 {
		t.Fatal("listener observation supplied missing action admission")
	}
	if id, ok := broker.ownedLoopbackFor(t.Context(), "conditional", endpoint); !ok || id != "actual-resource" || observed != 1 {
		t.Fatal("narrow conditional observation was not checked")
	}
	if _, ok := broker.ownedLoopbackFor(t.Context(), "conditional", netip.MustParseAddrPort("127.0.0.1:8124")); ok || observed != 1 {
		t.Fatal("conditional admission widened ports")
	}
	delete(broker.tokens, "conditional")
	if _, ok := broker.ownedLoopbackFor(t.Context(), "conditional", endpoint); ok {
		t.Fatal("released action retained authority")
	}
}

// Disabled approvals stand down ask-only checks but never an authored deny:
// a denied host stays decided-denied while an unruled host is allowed.
func TestEgressDenyRuleHoldsWhenApprovalsAreDisabled(t *testing.T) {
	SetApprovalsDisabledSource(func(EgressCommand) bool { return true })
	t.Cleanup(func() { SetApprovalsDisabledSource(nil) })
	withRule(t, EgressRuleDeny, "denied.example")
	cmd := EgressCommand{SessionID: "session"}
	b := newTestBroker()

	denied := egressproxy.Endpoint{Host: hosttest.Host("denied.example"), Port: 443, Transport: egressproxy.TransportHTTPConnect}
	if allow, decided, reason, _, _ := b.ruleOrPosture(t.Context(), cmd, denied, "test"); allow || !decided || reason != "egress_rule_deny" {
		t.Fatalf("deny rule under disabled approvals = allow %v decided %v reason %q, want a decided deny", allow, decided, reason)
	}
	other := egressproxy.Endpoint{Host: hosttest.Host("other.example"), Port: 443, Transport: egressproxy.TransportHTTPConnect}
	if allow, decided, _, _, _ := b.ruleOrPosture(t.Context(), cmd, other, "test"); !allow || !decided {
		t.Fatalf("unruled host under disabled approvals = allow %v decided %v, want a decided allow", allow, decided)
	}
}

type shippedEgressRule struct {
	PackID   string
	RuleID   string
	Title    string
	Level    string
	Exact    []string
	Suffixes []string
}

type confineDetectionAdapter struct {
	rules []shippedEgressRule
}

func (a confineDetectionAdapter) Match(obs EgressDetectionObservation) (EgressDetectionCitation, bool) {
	host := obs.Endpoint.Host.String()
	if host == "" {
		return EgressDetectionCitation{}, false
	}
	for _, r := range a.rules {
		matched := false
		for _, exact := range r.Exact {
			if host == exact {
				matched = true
				break
			}
		}
		if !matched {
			for _, suffix := range r.Suffixes {
				if strings.HasSuffix(host, suffix) {
					matched = true
					break
				}
			}
		}
		if matched {
			return EgressDetectionCitation{
				PackID:    r.PackID,
				RuleID:    r.RuleID,
				RuleTitle: r.Title,
				Level:     r.Level,
				External:  true,
			}, true
		}
	}
	return EgressDetectionCitation{}, false
}

func (a confineDetectionAdapter) Escalates(m EgressDetectionCitation, posture gate.Posture) bool {
	switch posture {
	case gate.PostureLight:
		return m.Level == "critical"
	case gate.PostureBalanced:
		return m.Level == "high" || m.Level == "critical"
	default:
		return m.Level == "medium" || m.Level == "high" || m.Level == "critical"
	}
}

func loadShippedConfineEgressCatalog(t *testing.T) ([]shippedEgressRule, [][]string) {
	t.Helper()
	entries, err := config.List(config.DetectionPacksDir)
	testutil.FailErr(t, "list bundled detection packs", err)
	var rules []shippedEgressRule
	var hostSets [][]string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		packID := entry.Name()
		dir := config.DetectionPacksDir.Join(packID)
		rulesDir := dir.Join("rules")
		ruleEnts, rErr := config.List(rulesDir)
		if rErr != nil {
			continue
		}
		for _, re := range ruleEnts {
			if re.IsDir() || (!strings.HasSuffix(re.Name(), ".yml") && !strings.HasSuffix(re.Name(), ".yaml")) {
				continue
			}
			body, readErr := config.Read(rulesDir.Join(re.Name()))
			testutil.FailErr(t, "read rule "+re.Name(), readErr)
			if rule, hosts, ok := parseShippedEgressRule(packID, body); ok {
				rules = append(rules, rule)
				if len(hosts) > 0 {
					hostSets = append(hostSets, hosts)
				}
			}
		}
	}
	return rules, hostSets
}

func parseShippedEgressRule(packID string, body []byte) (shippedEgressRule, []string, bool) {
	var raw struct {
		ID        string `yaml:"id"`
		Title     string `yaml:"title"`
		Level     string `yaml:"level"`
		LogSource struct {
			Service string `yaml:"service"`
		} `yaml:"logsource"`
		Detection map[string]any `yaml:"detection"`
	}
	if err := yaml.Unmarshal(body, &raw); err != nil || raw.LogSource.Service != "egress_observed" {
		return shippedEgressRule{}, nil, false
	}
	rule := shippedEgressRule{
		PackID: packID,
		RuleID: raw.ID,
		Title:  raw.Title,
		Level:  strings.ToLower(strings.TrimSpace(raw.Level)),
	}
	var hosts []string
	var walk func(v any, suffix bool)
	walk = func(v any, suffix bool) {
		switch x := v.(type) {
		case string:
			h := strings.ToLower(strings.TrimSpace(x))
			if h == "" {
				return
			}
			if suffix {
				rule.Suffixes = append(rule.Suffixes, h)
				if strings.HasPrefix(h, ".") {
					hosts = append(hosts, "probe"+h)
				} else {
					hosts = append(hosts, h)
				}
			} else {
				rule.Exact = append(rule.Exact, h)
				hosts = append(hosts, h)
			}
		case []any:
			for _, elem := range x {
				walk(elem, suffix)
			}
		case map[string]any:
			for k, val := range x {
				if k == "DestinationHostname" {
					walk(val, false)
				} else if k == "DestinationHostname|endswith" {
					walk(val, true)
				} else if strings.HasPrefix(k, "selection") {
					walk(val, false)
				}
			}
		}
	}
	walk(raw.Detection, false)
	return rule, hosts, true
}

// TestI11ConfinedProxyPreRunMatchesDecideVerdictEndpointProperty verifies the
// confined_proxy half of systemic invariant I11 (Decisions 040, 041, 042, 046)
// directly against egressBroker.decideVerdictEndpoint with zero test-only
// production exports, ranging over every shipped egress_observed detection rule,
// generated user egress rules (deny/ask), package-execution vs non-package calls,
// all postures, and every transport egressproxy admits.
func TestI11ConfinedProxyPreRunMatchesDecideVerdictEndpointProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("UA06_EGRESS_PARITY_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse UA06_EGRESS_PARITY_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))

	rules, hostSets := loadShippedConfineEgressCatalog(t)
	if len(hostSets) == 0 {
		t.Fatal("shipped detection catalog contained no egress_observed rules")
	}

	currentPosture := gate.PostureBalanced
	denyHosts := map[string]bool{}
	askHosts := map[string]bool{}
	var resolverCalls atomic.Int32
	var lastResolverRule *EgressUserRule
	var lastResolverDet *EgressDetectionCitation

	SetEgressDetectionSource(confineDetectionAdapter{rules: rules})
	SetDetectionApprovalPosture(func(EgressCommand) gate.Posture { return currentPosture })
	unsetRule := SetEgressRuleEvaluator(func(_ context.Context, _ EgressCommand, dest hostscope.Host) EgressRuleResult {
		host := dest.String()
		h := strings.ToLower(strings.TrimSpace(host))
		if denyHosts[h] {
			return EgressRuleResult{Effect: EgressRuleDeny, Pattern: h}
		}
		if askHosts[h] {
			return EgressRuleResult{Effect: EgressRuleAsk, Pattern: h}
		}
		return EgressRuleResult{}
	})
	SetEgressResolver(func(_ context.Context, cmd EgressCommand, _ egressproxy.Endpoint, det *EgressDetectionCitation) bool {
		resolverCalls.Add(1)
		lastResolverRule = cmd.UserRule
		lastResolverDet = det
		return true
	})
	t.Cleanup(func() {
		SetEgressDetectionSource(nil)
		SetDetectionApprovalPosture(nil)
		unsetRule()
		SetEgressResolver(nil)
	})

	postures := []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict}
	ports := []uint16{80, 443, 8443}
	totalIters := max(24, len(hostSets)+10)

	for iter := 0; iter < totalIters; iter++ {
		currentPosture = postures[iter%len(postures)]
		port := ports[iter%len(ports)]

		var host string
		cmd := EgressCommand{
			SessionID:     fmt.Sprintf("sess-i11-proxy-%d", iter),
			RootSessionID: fmt.Sprintf("sess-i11-proxy-%d", iter),
			ProjectID:     "proj-i11-proxy",
			ToolCallID:    fmt.Sprintf("call-i11-proxy-%d", iter),
			ActionID:      fmt.Sprintf("act-i11-proxy-%d", iter),
			ToolName:      "command",
		}
		switch {
		case iter < len(hostSets):
			hosts := hostSets[iter]
			host = hosts[rng.Intn(len(hosts))]
		case iter == len(hostSets):
			host = fmt.Sprintf("denied-proxy-%d.example.test", iter)
			denyHosts[host] = true
		case iter == len(hostSets)+1:
			host = fmt.Sprintf("ask-proxy-%d.example.test", iter)
			askHosts[host] = true
		case iter == len(hostSets)+2:
			host = fmt.Sprintf("pkg-undeclared-%d.example.test", iter)
			cmd.ReducedPackageExecution = true
			cmd.DeclaredHosts = []string{"pkg-declared.example.test"}
		case iter == len(hostSets)+3:
			host = "pkg-declared.example.test"
			cmd.ReducedPackageExecution = true
			cmd.DeclaredHosts = []string{host}
		default:
			if rng.Intn(3) == 0 {
				host = fmt.Sprintf("198.51.100.%d", 1+(iter%200))
			} else {
				host = fmt.Sprintf("gen-proxy-%d.example.test", iter)
			}
		}
		cmd.CommandLine = fmt.Sprintf("curl -s http://%s:%d/resource", host, port)

		preEP := egressproxy.Endpoint{Host: hosttest.Host(host), Port: port, Transport: egressproxy.TransportHTTPConnect}
		preDec := DecidePreRunEgress(t.Context(), cmd, preEP, EgressOriginConfinedProxy)

		// Side 1 & 2: Before approval, compare pre-run decision against the real
		// decideVerdictEndpoint path across EVERY transport egressproxy admits.
		for _, transport := range egressproxy.AllTransports() {
			tEP := egressproxy.Endpoint{Host: hosttest.Host(host), Port: port, Transport: transport}
			oracleCmd := cmd
			oracleCmd.ActionID = fmt.Sprintf("%s-oracle-%s", cmd.ActionID, transport)
			token := "tok-" + oracleCmd.ActionID
			egressBroker.mu.Lock()
			egressBroker.tokens[token] = oracleCmd
			egressBroker.mu.Unlock()

			resolverCalls.Store(0)
			lastResolverRule, lastResolverDet = nil, nil
			verdict := egressBroker.decideVerdictEndpoint(t.Context(), token, tEP)

			egressBroker.mu.Lock()
			delete(egressBroker.tokens, token)
			egressBroker.mu.Unlock()
			ForgetEgressAction(oracleCmd.SessionID, oracleCmd.ActionID)

			if preDec.Decided {
				if verdict.Allowed != preDec.Allowed || resolverCalls.Load() != 0 {
					t.Fatalf("I11 PROXY VIOLATION seed=%d iter=%d transport=%s posture=%s ep=%s:%d: pre=(decided=true allow=%v reason=%q) but decideVerdictEndpoint=(allow=%v reason=%q resolverCalls=%d)",
						seed, iter, transport, currentPosture, host, port, preDec.Allowed, preDec.Reason, verdict.Allowed, verdict.Reason, resolverCalls.Load())
				}
				continue
			}
			if resolverCalls.Load() != 1 {
				t.Fatalf("I11 PROXY VIOLATION seed=%d iter=%d transport=%s posture=%s ep=%s:%d: pre undecided but decideVerdictEndpoint resolverCalls=%d (want 1)",
					seed, iter, transport, currentPosture, host, port, resolverCalls.Load())
			}
			if !reflect.DeepEqual(preDec.Rule, lastResolverRule) || !reflect.DeepEqual(preDec.Detection, lastResolverDet) {
				t.Fatalf("I11 PROXY VIOLATION seed=%d iter=%d transport=%s posture=%s ep=%s:%d: rule/detection mismatch\n  pre=(rule=%+v det=%+v)\n  in =(rule=%+v det=%+v)",
					seed, iter, transport, currentPosture, host, port, preDec.Rule, preDec.Detection, lastResolverRule, lastResolverDet)
			}
		}

		// Side 3: After recording the pre-run approval, EVERY transport
		// egressproxy admits settles with Allowed == true and ZERO resolver calls.
		if !preDec.Decided {
			approvedCmd := cmd
			approvedCmd.UserRule = preDec.Rule
			RecordApprovedEgressAction(approvedCmd, preEP, preDec.Detection)
			token := "tok-approved-" + approvedCmd.ActionID
			egressBroker.mu.Lock()
			egressBroker.tokens[token] = approvedCmd
			egressBroker.mu.Unlock()
			for _, transport := range egressproxy.AllTransports() {
				tEP := egressproxy.Endpoint{Host: hosttest.Host(host), Port: port, Transport: transport}
				resolverCalls.Store(0)
				verdict := egressBroker.decideVerdictEndpoint(t.Context(), token, tEP)
				if !verdict.Allowed || resolverCalls.Load() != 0 {
					t.Fatalf("I11 PROXY VIOLATION seed=%d iter=%d transport=%s ep=%s:%d: after pre-run approval decideVerdictEndpoint=(allow=%v resolverCalls=%d), want allow=true resolverCalls=0",
						seed, iter, transport, host, port, verdict.Allowed, resolverCalls.Load())
				}
			}
			egressBroker.mu.Lock()
			delete(egressBroker.tokens, token)
			egressBroker.mu.Unlock()
			ForgetEgressAction(approvedCmd.SessionID, approvedCmd.ActionID)
		}
	}
}
