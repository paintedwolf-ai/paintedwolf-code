package toolexecution

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDestinationOpacityComesFromTransport(t *testing.T) {
	cmd := confine.EgressCommand{}
	http := destinationFact(cmd, egressproxy.Endpoint{
		Host: "127.0.0.1", Port: 8872, Transport: egressproxy.TransportHTTPRequest,
	}, "", "")
	if http.Opaque {
		t.Fatal("parsed HTTP request reported as opaque")
	}
	for _, transport := range []egressproxy.Transport{
		egressproxy.TransportHTTPConnect, egressproxy.TransportSocksTCP,
	} {
		fact := destinationFact(cmd, egressproxy.Endpoint{Host: "example.com", Port: 443, Transport: transport}, "", "")
		if !fact.Opaque {
			t.Fatalf("%s tunnel reported as inspectable", transport)
		}
	}
}

func TestLoopbackEgressComposesTaskCapability(t *testing.T) {
	exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	exec.Boundary.SetSessionLoopbackGrant(func(_ context.Context, sessionID, parentSessionID string) (bool, []uint16) {
		if sessionID != "worker" || parentSessionID != "chat" {
			t.Fatalf("grant lookup = (%q, %q)", sessionID, parentSessionID)
		}
		return true, []uint16{8872}
	})
	cmd := confine.EgressCommand{SessionID: "worker", RootSessionID: "chat"}
	if !exec.Network.loopbackLeaseCovers(t.Context(), cmd, egressproxy.Endpoint{Host: "127.0.0.1", Port: 8872}) {
		t.Fatal("approved loopback port did not cover mediated egress")
	}
	if exec.Network.loopbackLeaseCovers(t.Context(), cmd, egressproxy.Endpoint{Host: "127.0.0.1", Port: 8873}) {
		t.Fatal("narrow loopback grant covered another port")
	}
	if exec.Network.loopbackLeaseCovers(t.Context(), cmd, egressproxy.Endpoint{Host: "example.com", Port: 8872}) {
		t.Fatal("loopback grant covered a remote host")
	}
	// Resolved addresses determine destination authority.
	for _, host := range []string{"localhost", "db.localhost", "exfil.localhost", "localhost."} {
		if exec.Network.loopbackLeaseCovers(t.Context(), cmd, egressproxy.Endpoint{Host: host, Port: 8872}) {
			t.Fatalf("loopback grant claimed %q from its spelling", host)
		}
	}
}

func detectionKey(cmd confine.EgressCommand, ep egressproxy.Endpoint, det *confine.EgressDetectionCitation) string {
	subject := egressAskFor(cmd, ep, det)
	return subject.ApprovalKey
}

func TestDetectionEgressApprovalKeyUsesExactExecutionAndRule(t *testing.T) {
	match := &confine.EgressDetectionCitation{PackID: "p", RuleID: "r", Level: "high"}
	base := confine.EgressCommand{
		SessionID: "chat", ProjectDir: "/project", ToolCallID: "tc-1",
		CommandLine: "script --mode read",
	}
	ep := egressproxy.Endpoint{Host: "api.example.com", Transport: egressproxy.TransportHTTPConnect, Port: 443}
	key := detectionKey(base, ep, match)
	if key == "" || key != detectionKey(base, ep, match) {
		t.Fatal("identical observations must have one stable coalesce key")
	}

	altered := base
	altered.CommandLine = "script --mode write"
	if key == detectionKey(altered, ep, match) {
		t.Fatal("altered commands must not share a detection decision")
	}
	otherRule := *match
	otherRule.RuleID = "another-rule"
	if key == detectionKey(base, ep, &otherRule) {
		t.Fatal("different rules must not share a detection decision")
	}
	correlated := *match
	correlated.CorrelationID = "corr-2"
	if key != detectionKey(base, ep, &correlated) {
		t.Fatal("correlation id must not change the detection decision")
	}
}

// A declared-set ask is identified by the set, so every endpoint in one fan-out
// resolves to one approval identity — and a different catalog is a different ask.
func TestDeclaredSetApprovalKeyIsTheSetNotTheEndpoint(t *testing.T) {
	hosts := []string{"crates.io", "pkg.go.dev", "registry.npmjs.org"}
	cmd := confine.EgressCommand{SessionID: "chat", ToolCallID: "tc-1", DeclaredHosts: hosts}

	first := egressAskFor(cmd, egressproxy.Endpoint{Host: "crates.io"}, nil)
	second := egressAskFor(cmd, egressproxy.Endpoint{Host: "pkg.go.dev"}, nil)
	if first.ApprovalKey == "" || first.ApprovalKey != second.ApprovalKey {
		t.Fatalf("endpoints of one declared set must share an approval key: %q vs %q", first.ApprovalKey, second.ApprovalKey)
	}

	// Host order is not identity.
	reordered := cmd
	reordered.DeclaredHosts = []string{"pkg.go.dev", "REGISTRY.NPMJS.ORG", "crates.io"}
	same := egressAskFor(reordered, egressproxy.Endpoint{Host: "crates.io"}, nil)
	if same.ApprovalKey != first.ApprovalKey {
		t.Fatal("the same set in a different order or case must not re-ask")
	}

	// A changed catalog is a new decision.
	widened := cmd
	widened.DeclaredHosts = append(append([]string(nil), hosts...), "evil.example")
	changed := egressAskFor(widened, egressproxy.Endpoint{Host: "crates.io"}, nil)
	if changed.ApprovalKey == first.ApprovalKey {
		t.Fatal("a widened destination set must re-ask")
	}
}

// Verifies that the card payload, grant identity args, and copy name the same destinations.
func TestDeclaredSetSubjectDescribesTheWholeSet(t *testing.T) {
	hosts := []string{"crates.io", "pkg.go.dev"}
	cmd := confine.EgressCommand{SessionID: "chat", ToolCallID: "tc-1", DeclaredHosts: hosts}
	subject := egressAskFor(cmd, egressproxy.Endpoint{Host: "crates.io"}, nil)

	if subject.Declared == nil || subject.Declared.HostCount != 2 {
		t.Fatalf("declared payload = %+v want 2 hosts", subject.Declared)
	}
	if subject.Contained.DeclaredHostCount != 2 || subject.Contained.DeclaredHostsDigest == "" {
		t.Fatalf("contained must carry the permit: %+v", subject.Contained)
	}
	if subject.Contained.DeclaredHostsDigest != subject.Declared.Digest {
		t.Fatal("the permit witness and the card payload must cite one digest")
	}
	if _, ok := subject.Args["host"]; ok {
		t.Fatal("a set ask must not present itself as a single-host ask")
	}
	if got, _ := subject.Args["host_count"].(int); got != 2 {
		t.Fatalf("args host_count = %v want 2", subject.Args["host_count"])
	}
	if !strings.Contains(subject.Title, "2 configured endpoints") {
		t.Fatalf("title should name the set: %q", subject.Title)
	}
	if !strings.Contains(subject.Explanation.AllowLine, "2 configured endpoints") {
		t.Fatalf("allow line should name what approval covers: %q", subject.Explanation.AllowLine)
	}
}

// Observed endpoints remain distinct from the declared approval set.
func TestSingleEndpointSubjectStillNamesItsHost(t *testing.T) {
	cmd := confine.EgressCommand{SessionID: "chat", ToolCallID: "tc-1"}
	ep := egressproxy.Endpoint{Host: "api.example.com", Transport: egressproxy.TransportHTTPConnect, Port: 443}
	subject := egressAskFor(cmd, ep, nil)
	if subject.Args["host"] != "api.example.com" {
		t.Fatalf("args = %+v", subject.Args)
	}
	if subject.Declared != nil {
		t.Fatal("an endpoint ask must not carry a declared-set payload")
	}
	if subject.ApprovalKey != "" {
		t.Fatal("an endpoint ask is identified by its action digest, not an override key")
	}
}

type testEgressDetectionAdapter struct {
	source *detectionpack.EgressSource
}

func (a testEgressDetectionAdapter) Match(observation confine.EgressDetectionObservation) (confine.EgressDetectionCitation, bool) {
	if a.source == nil {
		return confine.EgressDetectionCitation{}, false
	}
	destinationIP := ""
	if addr, err := netip.ParseAddr(observation.Endpoint.Host); err == nil {
		destinationIP = addr.String()
	}
	m, ok := a.source.Match(detectionpack.EgressObservation{
		DestinationHostname: observation.Endpoint.Host,
		DestinationPort:     observation.Endpoint.Port,
		DestinationIP:       destinationIP,
		Transport:           string(observation.Endpoint.Transport),
		SessionID:           observation.SessionID,
		ActionID:            observation.ActionID,
		Origin:              observation.Origin,
		DecisionStage:       observation.DecisionStage,
		RequestMethod:       observation.Endpoint.RequestMethod,
		RequestPath:         observation.Endpoint.RequestPath,
	}, observation.Image, observation.CommandLine)
	if !ok {
		return confine.EgressDetectionCitation{}, false
	}
	return confine.EgressDetectionCitation{
		PackID: m.PackID, RuleID: m.RuleID, RuleTitle: m.RuleTitle, Level: m.Level,
		External: m.External, Local: m.Local, Unrecoverable: m.Unrecoverable, Tagged: m.Tagged,
		CorrelationID: m.CorrelationID,
	}, true
}

func (a testEgressDetectionAdapter) Escalates(match confine.EgressDetectionCitation, posture gate.Posture) bool {
	return detectionpack.Escalates(detectionpack.Level(match.Level), posture)
}

type shippedEgressRuleSample struct {
	ruleID string
	hosts  []string
}

func loadShippedDetectionPacksAndHosts(t *testing.T) ([]detectionpack.Pack, []shippedEgressRuleSample) {
	t.Helper()
	entries, err := config.List(config.DetectionPacksDir)
	testutil.FailErr(t, "list bundled detection packs", err)
	var packs []detectionpack.Pack
	var samples []shippedEgressRuleSample
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := config.DetectionPacksDir.Join(entry.Name())
		manifest, err := config.Read(dir.Join(detectionpack.PackManifestFile))
		testutil.FailErr(t, "read pack manifest "+entry.Name(), err)
		files := detectionpack.PackFiles{
			DirName:  dir.Base(),
			Source:   detectionpack.SourceBundled,
			Manifest: manifest,
		}
		rulesDir := dir.Join(detectionpack.PackRulesDir)
		if ruleEnts, rErr := config.List(rulesDir); rErr == nil {
			for _, re := range ruleEnts {
				if _, ok := detectionpack.RuleFileSlug(re.Name()); re.IsDir() || !ok {
					continue
				}
				body, readErr := config.Read(rulesDir.Join(re.Name()))
				testutil.FailErr(t, "read rule "+re.Name(), readErr)
				files.Rules = append(files.Rules, detectionpack.RuleFile{Name: re.Name(), Body: body})
				if sample, ok := extractEgressRuleSample(body); ok {
					samples = append(samples, sample)
				}
			}
		}
		pack, warnings := detectionpack.ParsePack(files)
		if len(warnings) != 0 || pack == nil {
			t.Fatalf("parse bundled detection pack %s: %v", entry.Name(), warnings)
		}
		packs = append(packs, *pack)
	}
	return packs, samples
}

func extractEgressRuleSample(body []byte) (shippedEgressRuleSample, bool) {
	var raw struct {
		ID        string `yaml:"id"`
		LogSource struct {
			Service string `yaml:"service"`
		} `yaml:"logsource"`
		Detection map[string]any `yaml:"detection"`
	}
	if err := yaml.Unmarshal(body, &raw); err != nil {
		return shippedEgressRuleSample{}, false
	}
	if raw.LogSource.Service != string(detectionpack.SourceEgressObserved) {
		return shippedEgressRuleSample{}, false
	}
	var hosts []string
	var walk func(v any, suffix bool)
	walk = func(v any, suffix bool) {
		switch x := v.(type) {
		case string:
			h := strings.TrimSpace(x)
			if h == "" {
				return
			}
			if suffix && strings.HasPrefix(h, ".") {
				h = "probe" + h
			}
			hosts = append(hosts, h)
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
	if len(hosts) == 0 {
		return shippedEgressRuleSample{}, false
	}
	return shippedEgressRuleSample{ruleID: raw.ID, hosts: hosts}, true
}

// parityRecordHITL is a real CheckpointManager that records every raised card
// and approves it on demand.
type parityRecordHITL struct {
	hitl.CheckpointManager
	mu       sync.Mutex
	requests []hitl.CheckpointRequest
}

func (m *parityRecordHITL) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	id := fmt.Sprintf("cp-parity-%d", len(m.requests))
	m.mu.Unlock()
	optionID := ""
	if req.ApprovalPlan != nil {
		optionID = req.ApprovalPlan.RecommendedOptionID
		for _, opt := range req.ApprovalPlan.Options {
			if opt.Rung == hitl.ApprovalRungOnce && !opt.Disabled {
				optionID = opt.ID
				break
			}
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: optionID},
	}, nil
}

func (m *parityRecordHITL) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (m *parityRecordHITL) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (m *parityRecordHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *parityRecordHITL) reset() {
	m.mu.Lock()
	m.requests = nil
	m.mu.Unlock()
}

func (m *parityRecordHITL) recorded() []hitl.CheckpointRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]hitl.CheckpointRequest(nil), m.requests...)
}

func generateDeclaredForm(rng *rand.Rand, host string, form int) string {
	switch form % 6 {
	case 0:
		return "https://" + host + "/resource"
	case 1:
		return "http://" + host + "/resource"
	case 2:
		return "https://" + net.JoinHostPort(host, "8443") + "/resource"
	case 3:
		return host
	case 4:
		return net.JoinHostPort(host, "8443")
	default:
		return net.JoinHostPort(host, "80")
	}
}

// TestPreRunEgressVerdictMatchesInRunHopProperty verifies systemic invariant
// I11 (Decisions 040, 041, 042): for any call and any destination known before
// it runs, the pre-run decision (refused, allowed, or asked with its gate,
// reasons, and detection) equals the decision the real in-run hop makes for
// that destination with nothing approved; and after the pre-run card is
// approved, that in-run hop raises zero cards.
//
// Inputs are drawn directly from the shipped detection catalog, generated user
// egress rules (allow/ask/deny), all transports/origins (attributed_host and
// confined_proxy), all declared-destination forms (URL, plain http URL, host,
// host:port, IP literal), package-execution vs non-package calls, and all
// posture levels.
func TestPreRunEgressVerdictMatchesInRunHopProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("UA06_EGRESS_PARITY_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse UA06_EGRESS_PARITY_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))

	packs, ruleSamples := loadShippedDetectionPacksAndHosts(t)
	if len(ruleSamples) == 0 {
		t.Fatal("shipped detection catalog contained no egress_observed rules")
	}
	cat, err := detectionpack.LoadCatalog(detectionpack.Input{Contributed: packs})
	testutil.FailErr(t, "load shipped detection catalog", err)
	egressSource := detectionpack.NewEgressSource(detectionpack.NewMatcher(cat))

	var currentPosture gate.Posture = gate.PostureBalanced
	denyHosts := map[string]bool{}
	askHosts := map[string]bool{}

	root := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	allowHost := "allowed-rule.example.test"
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	_, err = approvalGate.ApplyGrant(hitl.ApprovalGrant{
		ID:                "grant-i11-allow-host",
		Scope:             hitl.ApprovalGrantScopeDevice,
		Title:             "Allow host",
		Coverage:          allowHost,
		GrantedByPersonID: "person-i11",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryHost,
			Pattern:  allowHost,
		},
	})
	testutil.FailErr(t, "apply host allow grant", err)

	mgr := &parityRecordHITL{}
	exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
	exec.Secrets.SetUntrustedIngestionSource(func(context.Context, string) (bool, error) { return true, nil })
	exec.Secrets.SetSecretExposureSource(func(context.Context, string) (bool, error) { return false, nil })
	exec.Network.SetEgressPostureSource(func(string) gate.Posture { return currentPosture })

	confine.SetEgressDetectionSource(testEgressDetectionAdapter{source: egressSource})
	confine.SetDetectionApprovalPosture(func(confine.EgressCommand) gate.Posture { return currentPosture })
	unsetRuleEval := confine.SetEgressRuleEvaluator(func(_ context.Context, _ confine.EgressCommand, host string) confine.EgressRuleResult {
		h := strings.ToLower(strings.TrimSpace(host))
		if denyHosts[h] {
			return confine.EgressRuleResult{Effect: confine.EgressRuleDeny, Pattern: h}
		}
		if askHosts[h] {
			return confine.EgressRuleResult{Effect: confine.EgressRuleAsk, Pattern: h}
		}
		return confine.EgressRuleResult{}
	})
	confine.SetEgressResolver(exec.Network.resolveEgress)
	t.Cleanup(func() {
		confine.SetEgressDetectionSource(nil)
		confine.SetDetectionApprovalPosture(nil)
		unsetRuleEval()
		confine.SetEgressResolver(nil)
	})

	postures := []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict}
	// Run enough iterations to cover every shipped egress_observed rule across
	// both transports, plus user allow/deny rules, package-execution calls,
	// and all declared-destination forms.
	totalIters := max(36, len(ruleSamples)*2+16)

	for iter := 0; iter < totalIters; iter++ {
		posture := postures[iter%len(postures)]
		currentPosture = posture
		isHTTP := iter%2 == 0

		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID:  fmt.Sprintf("sess-i11-%d", iter),
				ProjectID:  "proj-i11",
				ToolCallID: fmt.Sprintf("call-i11-%d", iter),
				Agent:      "implement",
			},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID: "root",
			},
		}

		// Pick the host source from the product catalogs & rule classes.
		var host string
		var declared []any
		pkgExec := false
		switch {
		case iter < len(ruleSamples)*2:
			sample := ruleSamples[iter/2]
			host = sample.hosts[rng.Intn(len(sample.hosts))]
		case iter == len(ruleSamples)*2:
			host = allowHost
		case iter == len(ruleSamples)*2+1:
			host = fmt.Sprintf("denied-%d.example.test", iter)
			denyHosts[host] = true
		case iter == len(ruleSamples)*2+2:
			host = fmt.Sprintf("ask-rule-%d.example.test", iter)
			askHosts[host] = true
		case iter == len(ruleSamples)*2+3 || iter == len(ruleSamples)*2+4:
			pkgExec = true
			host = fmt.Sprintf("pkg-undeclared-%d.example.test", iter)
			tc.Files.PackageExecution = &packageexec.Execution{
				AllowedHosts: []string{"pkg-declared.example.test"},
			}
		case iter == len(ruleSamples)*2+5:
			pkgExec = true
			host = "pkg-declared.example.test"
			tc.Files.PackageExecution = &packageexec.Execution{
				AllowedHosts: []string{host},
			}
		default:
			if rng.Intn(4) == 0 {
				host = fmt.Sprintf("198.51.100.%d", 1+(iter%200))
			} else {
				host = fmt.Sprintf("gen-%d.example.test", iter)
			}
		}

		// Draw declared-destination forms from the full set accepted by
		// egressproxy and ParseHTTPRequestTarget.
		formA := generateDeclaredForm(rng, host, iter)
		formB := generateDeclaredForm(rng, host, iter+3)
		declared = []any{formA}
		if formB != formA && rng.Intn(2) == 1 {
			declared = append(declared, formB)
		}

		var tool string
		var args map[string]any
		if isHTTP {
			tool = "http_request"
			urlScheme := "https"
			if iter%3 == 0 {
				urlScheme = "http"
			}
			rawURL := urlScheme + "://" + host + "/resource"
			if iter%5 == 0 {
				rawURL = "https://" + net.JoinHostPort(host, "8443") + "/resource"
			}
			args = map[string]any{
				"url":    rawURL,
				"method": "GET",
				"capability_request": map[string]any{
					"direct_ip": map[string]any{
						"declared_destinations": declared,
					},
				},
			}
		} else {
			tool = "command"
			args = map[string]any{
				"command": "curl -s " + formA,
				"capability_request": map[string]any{
					"direct_ip": map[string]any{
						"declared_destinations": declared,
					},
				},
			}
		}

		targets := knownPreRunEgressTargets(tool, args, tc)
		if len(targets) == 0 {
			t.Fatalf("seed=%d iter=%d tool=%s host=%s: expected >= 1 known pre-run target", seed, iter, tool, host)
		}

		// Side 1: Pre-run preparePreRunEgress.
		prepCtx := hitl.WithApprovalPreparation(egressgate.WithReviewedRecipients(t.Context()))
		reviews, pending, preErr := preparePreRunEgress(exec, prepCtx, tool, args, tc)

		// Index pre-run reviews by (host, port) via pending items.
		preByEP := map[string]*hitl.PreparedApproval{}
		for i, p := range pending {
			k := strings.ToLower(p.ep.Host) + ":" + strconv.Itoa(int(p.ep.Port))
			preByEP[k] = reviews[i]
		}

		// Side 2: Real in-run hop oracle (NO reviewed recipients, fresh uncached ActionID).
		for _, target := range targets {
			oracleCmd := target.cmd
			oracleCmd.ActionID = target.cmd.ActionID + "-oracle"
			mgr.reset()
			var inAllowed bool
			if isHTTP {
				if target.ep.Transport == egressproxy.TransportHTTPRequest {
					inAllowed = confine.DecideAttributedHTTPRequest(
						t.Context(),
						oracleCmd,
						net.JoinHostPort(target.ep.Host, strconv.Itoa(int(target.ep.Port))),
						target.ep.RequestMethod,
						target.ep.RequestPath,
					)
				} else {
					inAllowed = confine.DecideAttributedEndpoint(t.Context(), oracleCmd, target.ep)
				}
			} else {
				inAllowed = confine.DecideConfinedProxyEndpoint(t.Context(), oracleCmd, target.ep).Allowed
			}
			inCards := mgr.recorded()
			confine.ForgetEgressAction(oracleCmd.SessionID, oracleCmd.ActionID)

			if preErr != nil {
				// Outright pre-run refusal must correspond to an outright in-run refusal with 0 cards.
				if inAllowed || len(inCards) != 0 {
					t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s posture=%s pkg=%v ep=%s:%d: pre-run refused (%v) but real in-run hop allowed=%v cards=%d",
						seed, iter, tool, posture, pkgExec, target.ep.Host, target.ep.Port, preErr, inAllowed, len(inCards))
				}
				continue
			}

			epKey := strings.ToLower(target.ep.Host) + ":" + strconv.Itoa(int(target.ep.Port))
			preReview, preAsked := preByEP[epKey]
			if !preAsked {
				if !inAllowed || len(inCards) != 0 {
					t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s posture=%s pkg=%v ep=%s:%d: pre-run decided allow but real in-run hop allowed=%v cards=%d",
						seed, iter, tool, posture, pkgExec, target.ep.Host, target.ep.Port, inAllowed, len(inCards))
				}
				continue
			}
			if len(inCards) != 1 {
				t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s posture=%s ep=%s:%d: pre-run asked but real in-run hop raised %d cards",
					seed, iter, tool, posture, target.ep.Host, target.ep.Port, len(inCards))
			}
			prePlan := preReview.Request.ApprovalPlan
			inPlan := inCards[0].ApprovalPlan
			if inPlan == nil {
				var compErr error
				inPlan, compErr = hitl.CompileCheckpointApprovalPlan(inCards[0])
				testutil.FailErr(t, "compile in-run approval plan", compErr)
			}
			if prePlan == nil || inPlan == nil {
				t.Fatalf("I11 VIOLATION seed=%d iter=%d: nil approval plan pre=%v in=%v", seed, iter, prePlan, inPlan)
			}
			if prePlan.Presentation.Gate != inPlan.Presentation.Gate ||
				!slices.Equal(prePlan.Reasons, inPlan.Reasons) ||
				!slices.Equal(prePlan.Presentation.Cited, inPlan.Presentation.Cited) {
				t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s posture=%s ep=%s:%d: plan mismatch\n  pre=(gate=%s reasons=%v cited=%+v)\n  in =(gate=%s reasons=%v cited=%+v)",
					seed, iter, tool, posture, target.ep.Host, target.ep.Port,
					prePlan.Presentation.Gate, prePlan.Reasons, prePlan.Presentation.Cited,
					inPlan.Presentation.Gate, inPlan.Reasons, inPlan.Presentation.Cited)
			}
			if !reflect.DeepEqual(preReview.Request.Detection, inCards[0].Detection) {
				t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s posture=%s ep=%s:%d: detection mismatch\n  pre=%+v\n  in =%+v",
					seed, iter, tool, posture, target.ep.Host, target.ep.Port,
					preReview.Request.Detection, inCards[0].Detection)
			}
		}

		// Side 3: After approving the pre-run card, the same in-run hop raises ZERO cards.
		if preErr == nil && len(pending) > 0 {
			reviewedCtx := egressgate.WithReviewedRecipients(t.Context())
			commitPreRunEgressApprovals(exec, reviewedCtx, pending)
			for _, item := range pending {
				mgr.reset()
				var afterAllowed bool
				if isHTTP {
					if item.ep.Transport == egressproxy.TransportHTTPRequest {
						afterAllowed = confine.DecideAttributedHTTPRequest(
							reviewedCtx,
							item.cmd,
							net.JoinHostPort(item.ep.Host, strconv.Itoa(int(item.ep.Port))),
							item.ep.RequestMethod,
							item.ep.RequestPath,
						)
					} else {
						afterAllowed = confine.DecideAttributedEndpoint(reviewedCtx, item.cmd, item.ep)
					}
				} else {
					afterAllowed = confine.DecideConfinedProxyEndpoint(reviewedCtx, item.cmd, item.ep).Allowed
				}
				afterCards := mgr.recorded()
				if !afterAllowed || len(afterCards) != 0 {
					t.Fatalf("I11 VIOLATION seed=%d iter=%d tool=%s ep=%s:%d: after approving pre-run card, real in-run hop allowed=%v cards=%d (want allowed=true, cards=0)",
						seed, iter, tool, item.ep.Host, item.ep.Port, afterAllowed, len(afterCards))
				}
			}
			confine.ForgetEgressAction(tc.Identity.SessionID, tc.EffectActionID())
		}
	}
}
