package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func newPostToolGuidanceManager(t *testing.T) *Host {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	catalogPath := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(catalogPath))
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadStock", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolPost)
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	pipeline.EnableAnchor(oar.AnchorCredentialAssignment)
	pipeline.EnableAnchor(oar.AnchorReferencePublication)
	mgr, _ := newTestManager(t)
	mgr.SetRejectFormatter(rejectFmt)
	mgr.SetOARPipeline(pipeline, oar.NewRenderer(rejectFmt, nil))
	return mgr
}

var doomLoopWarnFloor = regexp.MustCompile(`paintedwolf\.repeat_count >= (\d+)`)

// doomLoopWarnAfter reads the repeat count DOOM_LOOP_REPEAT_WARN first fires at
// from the loaded policy unit.
func doomLoopWarnAfter(t *testing.T, mgr *Host) int {
	t.Helper()
	for _, rule := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if rule.ID != "DOOM_LOOP_REPEAT_WARN" {
			continue
		}
		floor := doomLoopWarnFloor.FindStringSubmatch(rule.When)
		if floor == nil {
			t.Fatalf("DOOM_LOOP_REPEAT_WARN declares no repeat_count floor: when=%q", rule.When)
		}
		n, err := strconv.Atoi(floor[1])
		testutil.FailErr(t, "parse DOOM_LOOP_REPEAT_WARN floor", err)
		return n
	}
	t.Fatal("DOOM_LOOP_REPEAT_WARN rule missing")
	return 0
}

// TestDoomLoopWarnBannerFiresOnOARPath verifies that the production post-tool
// anchor carries the soft warning well before the hard block.
func TestDoomLoopWarnBannerFiresOnOARPath(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-1"}
	args := map[string]any{"path": "lycaon/internal/api/mcp_handlers.go", "pattern": "mcpProjectDir"}

	for count := doomLoopWarnAfter(t, mgr); count <= loopguard.DoomLoopMaxAttempts; count++ {
		out, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "grep", args, `{"matches":[]}`, count, guidance.ToolResultFacts{})
		if !strings.Contains(out, "DOOM_LOOP_REPEAT_WARN") {
			t.Fatalf("identical completion #%d carried no warn banner: %q", count, out)
		}
	}
}

func TestDoomLoopWarnForCommandOutputRoutesToProcessWait(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-1"}
	args := map[string]any{"handle": "cmd-docker-1", "cursor": 15395}

	out, _ := mgr.ToolPolicy.AfterTool(
		toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"wait"})), sess, "command_output", args, `{"running":true,"next_cursor":15395}`,
		doomLoopWarnAfter(t, mgr), guidance.ToolResultFacts{},
	)
	for _, want := range []string{
		"DOOM_LOOP_REPEAT_WARN",
		"`wait(",
		"cmd-docker-1",
		"process_done",
		"exact `next_cursor`",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("command_output warning missing %q:\n%s", want, out)
		}
	}
}

func TestDoomLoopBlockForCommandOutputRoutesToProcessWait(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	mgr.ToolPolicy.Pipeline.EnableAnchor(oar.AnchorToolPreInvoke)
	reject, err := mgr.ToolPolicy.FormatDoomLoopReject(
		toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"wait"})), "sess-1", "command_output",
		map[string]any{"handle": "cmd-docker-1", "cursor": 15395},
		loopguard.DoomLoopMaxAttempts, "",
	)
	testutil.FailErr(t, "format command_output doom block", err)
	if reject == nil {
		t.Fatal("command_output repetition did not render a block")
	}
	for _, want := range []string{"DOOM_LOOP_REPEAT", "`wait(", "cmd-docker-1", "process_done"} {
		if !strings.Contains(reject.Body, want) {
			t.Fatalf("command_output block missing %q:\n%s", want, reject.Body)
		}
	}
}

// TestFruitlessSearchBannerFiresOnOARPath verifies that the third fruitless
// search for one question carries guidance even when the arguments differ.
func TestFruitlessSearchBannerFiresOnOARPath(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	guard := loopguard.NewMemoryDoomLoopGuard()
	mgr.SetDoomLoopGuard(guard)
	sess := &api.Session{ID: "sess-1"}
	ctx := context.Background()

	rewordings := []map[string]any{
		{"pattern": "hardenSpawn|reapProcessGroup", "path": "lycaon", "path_glob": "*.go"},
		{"pattern": "hardenSpawn|reapProcessGroup", "path": "lycaon"},
		{"pattern": "hardenSpawn|reapProcessGroup", "path": "lycaon", "include_hidden": true},
	}
	var out string
	for _, args := range rewordings {
		if _, err := guard.RecordSearchOutcome(ctx, sess.ID, "grep", args, false); err != nil {
			testutil.FailErr(t, "record fruitless", err)
		}
		out, _ = mgr.ToolPolicy.AfterTool(ctx, sess, "grep", args, `{"matches":[]}`, 1, guidance.ToolResultFacts{})
	}
	if !strings.Contains(out, "DOOM_LOOP_FRUITLESS_SEARCH") {
		t.Fatalf("third fruitless rewording carried no banner: %q", out)
	}
}

// TestDoomLoopWarnBannerQuietBelowThreshold keeps the warn from firing on the
// first call of a pair — a single repeat is normal tool use, not a loop.
func TestDoomLoopWarnBannerQuietBelowThreshold(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-1"}
	args := map[string]any{"path": "README.md"}

	out, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "read", args, "body", 1, guidance.ToolResultFacts{})
	if strings.Contains(out, "DOOM_LOOP_REPEAT_WARN") {
		t.Fatalf("first attempt must not warn: %q", out)
	}
}

func TestRemotePackageDestinationBannerGivesNonWideningRecovery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-package"}
	obs := confine.Observation{
		Applied: true, Network: confine.NetworkProxyOnly.Name(),
		DenialSubject: confine.DenialSubjectPackageHost,
		Destination:   "gitea.example.com",
		Signals:       []string{confine.SignalBoundaryRefused, confine.SignalRemotePackageDestinationDenied},
	}
	out, facts := mgr.ToolPolicy.AfterTool(
		context.Background(), sess, "command", map[string]any{"command": "go run code.gitea.io/tea@v1.3.3"},
		`{"exit_code":1,"network_mode":"proxy_only"}`, 1, guidance.ToolResultFacts{Confine: obs},
	)
	for _, want := range []string{"Code: REMOTE_PACKAGE_EXECUTION_DESTINATION_DENIED", "gitea.example.com"} {
		if !strings.Contains(out, want) {
			t.Fatalf("remote package guidance missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Fix:") || strings.Contains(out, "Next:") {
		t.Fatalf("destination denial invented a widening or retry recipe: %s", out)
	}
	if !facts.HasCode(isolation.CodeRemotePackageDestinationDenied) {
		t.Fatalf("facts = %+v", facts)
	}
	if strings.Contains(out, "Code: SANDBOX_BOUNDARY_REFUSED") {
		t.Fatalf("remote package guidance offered contradictory recovery:\n%s", out)
	}
}

func TestVerifyUnverifiableBannerFiresOnConfineStop(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-verify"}
	obs := confine.StampRefusal("verify", sess.ID,
		confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly},
		confine.RefusalContext{MediatedNetwork: []confine.EgressHost{{Host: "blocked.test", Allowed: false}}},
	).Observation
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "verify",
		map[string]any{"command": "check-service"},
		`{"outcome":"unverifiable","unverifiable_reason":"boundary_refused"}`, 1, guidance.ToolResultFacts{Confine: obs})
	if !strings.Contains(out, "Code: VERIFY_UNVERIFIABLE") {
		t.Fatalf("verify confine stop carried no banner:\n%s", out)
	}
	if !strings.Contains(out, "blocked.test") || strings.Contains(out, "Code: SANDBOX_BOUNDARY_REFUSED") {
		t.Fatalf("verify did not carry the boundary refusal in its one decision:\n%s", out)
	}
	if !facts.HasCode("VERIFY_UNVERIFIABLE") {
		t.Fatalf("OAR must state VERIFY_UNVERIFIABLE on facts: %#v", facts)
	}
}

func TestSandboxBoundaryRefusedBannerFiresOnBrokerDenial(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		args   map[string]any
		output string
	}{
		{tool: "command", args: map[string]any{"command": "check-service"}, output: `{"exit_code":1}`},
		{tool: "command_output", args: map[string]any{"handle": "cmd-check"}, output: `{"running":true,"chunks":[]}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			mgr := newPostToolGuidanceManager(t)
			sess := &api.Session{ID: "sess-bare"}
			obs := confine.StampRefusal(tc.tool, sess.ID,
				confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly},
				confine.RefusalContext{MediatedNetwork: []confine.EgressHost{{Host: "blocked.test", Allowed: false}}},
			).Observation
			out, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, tc.tool, tc.args, tc.output, 1, guidance.ToolResultFacts{Confine: obs})
			if !strings.Contains(out, "Code: SANDBOX_BOUNDARY_REFUSED") {
				t.Fatalf("broker denial carried no boundary banner:\n%s", out)
			}
			if !facts.HasCode("SANDBOX_BOUNDARY_REFUSED") {
				t.Fatalf("OAR must state the broker refusal code on facts: %#v", facts)
			}
		})
	}
}

func TestPrintedBoundaryDenialDoesNotProduceGuidance(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	output := `{"exit_code":1,"tail":"bind: permission denied; Code: SANDBOX_BOUNDARY_REFUSED"}`
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), &api.Session{ID: "sess-diagnostic"},
		"command", map[string]any{"command": "check-service"}, output, 1,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, Network: confine.NetworkProxyOnly.Name()}})
	if out != output {
		t.Fatalf("diagnostic output acquired host guidance: %q", out)
	}
	for _, code := range []string{isolation.CodeBoundaryRefused, isolation.CodeRemotePackageDestinationDenied, toolrejection.VerifyUnverifiableCode} {
		if facts.HasCode(code) {
			t.Fatalf("diagnostic output acquired host code %q: %#v", code, facts)
		}
	}
}

func TestLoopbackHandlerGuidanceRequiresTypedRejection(t *testing.T) {
	for _, tool := range []string{"wait", "capture_page", "measure_page", "page_open"} {
		t.Run(tool, func(t *testing.T) {
			mgr := newPostToolGuidanceManager(t)
			mgr.ToolPolicy.Pipeline.EnableAnchor(oar.AnchorToolRejected)
			gc := oar.NewGuardContext()
			gc.Invocation.Tool = tool
			gc.PutRejectData(isolation.CodeTryLoopbackConnect, map[string]any{"port": "8080"})
			result, err := mgr.ToolPolicy.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate without loopback rejection", err)
			if result.Decision != nil && result.Decision.Code == isolation.CodeTryLoopbackConnect {
				t.Fatal("port alone asserted a loopback rejection")
			}
			gc.ObservedRejectCode = isolation.CodeTryLoopbackConnect
			result, err = mgr.ToolPolicy.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate typed loopback rejection", err)
			if !result.Enforced || result.Decision == nil || result.Decision.Code != isolation.CodeTryLoopbackConnect {
				t.Fatalf("typed loopback rejection = %#v", result)
			}
			if result.Decision.Data["port"] != "8080" {
				t.Fatalf("loopback recovery lost port: %#v", result.Decision.Data)
			}
		})
	}
}

func newWeakSecretMintGuidanceManager(t *testing.T) (*Host, *secretharvest.Runtime) {
	t.Helper()
	mgr := newPostToolGuidanceManager(t)
	ins, err := secretmint.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x11}, 32))
	testutil.FailErr(t, "NewFingerprinter", err)
	harvest := secretharvest.NewRuntime(fp)
	mgr.ToolPolicy.SetCredentialSlotProvider(func(context.Context, *api.Session) *secretmint.Inspector { return ins })
	mgr.ToolPolicy.SetSecretFingerprinter(fp)
	mgr.ToolPolicy.SetHarvestedFingerprint(func(root string, fp secretmatch.SecretFingerprint) bool {
		return harvest.Has(root, fp)
	})
	return mgr, harvest
}

func TestWeakSecretMintBannerFiresOnHtpasswd(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-mint"}
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command",
		map[string]any{"command": "htpasswd -b user password"},
		`{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if !strings.Contains(out, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("mint command carried no banner:\n%s", out)
	}
	if !facts.HasCode("WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("OAR must state the code on facts: %#v", facts)
	}
}

func TestWeakSecretMintSilentOnUse(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-use"}
	out, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command",
		map[string]any{"command": "mysql -p password"},
		`{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(out, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("use-shaped mysql -p must stay silent:\n%s", out)
	}
}

func TestWeakSecretMintSilentOnHarvest(t *testing.T) {
	mgr, harvest := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-harvest"}
	harvest.Harvest(secretharvest.ContainerRead{RootSessionID: sess.ID, Container: ".env", Content: []byte("MYSQL_PASSWORD=password\n")})
	out, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command",
		map[string]any{"command": "htpasswd -b user password"},
		`{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(out, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("harvested value is use, not mint:\n%s", out)
	}
}

func TestWeakSecretMintCounterSuppressesSecondIdenticalMint(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-dedup"}
	args := map[string]any{"command": "htpasswd -b user password"}
	first, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", args, `{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if !strings.Contains(first, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("first mint must hint:\n%s", first)
	}
	second, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", args, `{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(second, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("second identical mint must be counted only once:\n%s", second)
	}
}

func TestWeakSecretMintBannerFiresOnComposeWrite(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-write-mint"}
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "write",
		map[string]any{"path": "compose.yaml", "content": "MYSQL_PASSWORD=password\n"},
		`{"ok":true}`, 1, guidance.ToolResultFacts{})
	if !strings.Contains(out, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("compose write mint carried no banner:\n%s", out)
	}
	if !facts.HasCode("WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("OAR must state the code on facts: %#v", facts)
	}
}

func TestWeakSecretMintCounterSpansWriteThenEdit(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-write-edit-dedup"}
	first, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "write",
		map[string]any{"content": "MYSQL_PASSWORD=password\n"},
		`{"ok":true}`, 1, guidance.ToolResultFacts{})
	if !strings.Contains(first, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("first write mint must hint:\n%s", first)
	}
	second, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "edit",
		map[string]any{"old_string": "x", "new_string": "MYSQL_PASSWORD=password\n"},
		`{"ok":true}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(second, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("second edit of the same value must be counted only once:\n%s", second)
	}
}

func TestWeakSecretMintSilentWhenHarvestThenWrite(t *testing.T) {
	mgr, harvest := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-harvest-write"}
	harvest.Harvest(secretharvest.ContainerRead{RootSessionID: sess.ID, Container: ".env", Content: []byte("MYSQL_PASSWORD=password\n")})
	out, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "write",
		map[string]any{"content": "MYSQL_PASSWORD=password\n"},
		`{"ok":true}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(out, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("harvested value reappearing in write is use, not mint:\n%s", out)
	}
}

func TestWeakSecretMintCounterSpansCommandThenWrite(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	sess := &api.Session{ID: "sess-cmd-write-dedup"}
	first, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command",
		map[string]any{"command": "htpasswd -b user password"},
		`{"exit_code":0}`, 1, guidance.ToolResultFacts{})
	if !strings.Contains(first, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("command mint must hint:\n%s", first)
	}
	second, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "write",
		map[string]any{"content": "MYSQL_PASSWORD=password\n"},
		`{"ok":true}`, 1, guidance.ToolResultFacts{})
	if strings.Contains(second, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("same fingerprint on write must be counted only once:\n%s", second)
	}
}

func TestWeakSecretPolicyOwnsMeasurementThresholds(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	cases := []struct {
		value string
		warn  bool
	}{
		{"password", true},
		{"A12345678901234", true},
		{"A123456789012345", false},
		{"correct horse battery staple", false},
		{"word word word word word", true},
		{"lowercaseonlylongvalue", true},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			output, facts := mgr.ToolPolicy.AfterTool(t.Context(), &api.Session{ID: tc.value}, "write", map[string]any{"content": "MYSQL_PASSWORD=" + tc.value + "\n"}, "written", 1, guidance.ToolResultFacts{})
			if facts.HasCode("WEAK_CREDENTIAL_LITERAL") != tc.warn {
				t.Fatalf("threshold for %q: warn=%v output=%s", tc.value, tc.warn, output)
			}
		})
	}
}

func TestFire5CredentialWarningsAreScopedBySessionAndFingerprint(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	args := map[string]any{"content": "MYSQL_PASSWORD=password\nPOSTGRES_PASSWORD=password1\n"}
	for _, sessionID := range []string{"first", "second"} {
		sess := &api.Session{ID: sessionID}
		output, _ := mgr.ToolPolicy.AfterTool(t.Context(), sess, "write", args, "written", 1, guidance.ToolResultFacts{})
		if got := strings.Count(output, "Code: WEAK_CREDENTIAL_LITERAL"); got != 2 {
			t.Fatalf("[OAR-FIRE-4] %s warned %d times: %s", sessionID, got, output)
		}
		output, _ = mgr.ToolPolicy.AfterTool(t.Context(), sess, "write", args, "written", 1, guidance.ToolResultFacts{})
		if strings.Contains(output, "WEAK_CREDENTIAL_LITERAL") {
			t.Fatalf("[OAR-FIRE-4] repeated credential warned again: %s", output)
		}
	}
}

func TestEval10CredentialMonitorDoesNotConsumeWarning(t *testing.T) {
	mgr, _ := newWeakSecretMintGuidanceManager(t)
	var rule *oar.Rule
	for _, candidate := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if candidate.ID == "WEAK_CREDENTIAL_LITERAL" {
			rule = candidate
		}
	}
	if rule == nil {
		t.Fatal("WEAK_CREDENTIAL_LITERAL rule missing")
	}
	sess := &api.Session{ID: "monitor"}
	args := map[string]any{"content": "MYSQL_PASSWORD=password\n"}
	rule.Enforcement = "monitor"
	output, _ := mgr.ToolPolicy.AfterTool(t.Context(), sess, "write", args, "written", 1, guidance.ToolResultFacts{})
	if strings.Contains(output, "WEAK_CREDENTIAL_LITERAL") {
		t.Fatal("[OAR-OPS-1] monitored warning was delivered")
	}
	rule.Enforcement = "enforce"
	output, _ = mgr.ToolPolicy.AfterTool(t.Context(), sess, "write", args, "written", 1, guidance.ToolResultFacts{})
	if !strings.Contains(output, "Code: WEAK_CREDENTIAL_LITERAL") {
		t.Fatalf("[OAR-OPS-1] monitor consumed warning: %s", output)
	}
}

func TestTemporaryAndOtherWriteRefusalsShareRecovery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	obs := confine.Observation{Applied: true, FailedStages: []string{"build"}, Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{
		{Operation: "file-write-create", Target: "/tmp/build", Layer: confine.FloorOutsideWriteRoots, Grant: "/tmp", Recovery: confine.RecoverWriteRoot},
		{Operation: "file-write-create", Target: "/outside/file", Layer: confine.FloorOutsideWriteRoots, Grant: "/outside", Recovery: confine.RecoverWriteRoot},
	}}}
	_, facts := mgr.ToolPolicy.AfterTool(t.Context(), &api.Session{ID: "chat"}, "command", map[string]any{"command": "build"}, "output", 1, guidance.ToolResultFacts{Confine: obs})
	if !facts.HasCode("SANDBOX_TRY_WRITE_ROOT") || !facts.Succeeded() {
		t.Fatalf("temporary and outside path recovery did not preserve the tool outcome: %+v", facts)
	}
}

func TestCommandSettledProcessesGuidanceSelectsOnlyAboveZero(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "chat-settled"}
	baseOutput := `{"status":0}`

	zeroOut, zeroFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, SettledProcesses: 0}},
	)
	if zeroFacts.HasCode("COMMAND_SETTLED_PROCESSES") {
		t.Fatalf("count 0 selected COMMAND_SETTLED_PROCESSES: %+v", zeroFacts)
	}
	if zeroOut != baseOutput {
		t.Fatalf("count 0 altered output: %q", zeroOut)
	}

	oneOut, oneFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, SettledProcesses: 1}},
	)
	if !oneFacts.HasCode("COMMAND_SETTLED_PROCESSES") || !oneFacts.Succeeded() {
		t.Fatalf("count 1 did not select COMMAND_SETTLED_PROCESSES while preserving outcome: %+v", oneFacts)
	}
	if oneOut == baseOutput {
		t.Fatal("count 1 rendered no guidance")
	}

	twoOut, twoFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, SettledProcesses: 2}},
	)
	if !twoFacts.HasCode("COMMAND_SETTLED_PROCESSES") || !twoFacts.Succeeded() {
		t.Fatalf("count 2 did not select COMMAND_SETTLED_PROCESSES while preserving outcome: %+v", twoFacts)
	}

	runningOut, runningFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command_output", map[string]any{"handle": "cmd-1"}, `{"running":true}`, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, Running: true, SettledProcesses: 0}},
	)
	if runningFacts.HasCode("COMMAND_SETTLED_PROCESSES") || runningOut != `{"running":true}` {
		t.Fatalf("running background job selected COMMAND_SETTLED_PROCESSES: %+v", runningFacts)
	}

	unconfinedOut, unconfinedFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: false, SettledProcesses: 1}},
	)
	if unconfinedFacts.HasCode("COMMAND_SETTLED_PROCESSES") || unconfinedOut != baseOutput {
		t.Fatalf("unconfined observation selected COMMAND_SETTLED_PROCESSES: %+v", unconfinedFacts)
	}
	t.Logf("RENDER_COUNT_0:\n%s\nRENDER_COUNT_1:\n%s\nRENDER_COUNT_2:\n%s", zeroOut, oneOut, twoOut)
}

func outsidePathSample(p string) pythonruntime.OutsidePathSample {
	return pythonruntime.OutsidePathSample{Path: p, PathID: sha256.Sum256([]byte(p))}
}

func TestPythonOutsidePathsPostInvokeOARDelivery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-outside-paths"}

	t.Run("clean_python_and_ordinary_command_emit_nothing", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool {
			return name == "cat"
		}))
		base := `{"exit_code":0,"stdout":"ok\n"}`
		for _, tool := range []string{"python", "command"} {
			out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, tool, map[string]any{}, base, 1, guidance.ToolResultFacts{})
			if out != base {
				t.Fatalf("%s without outside denials modified output: %q", tool, out)
			}
			if facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
				t.Fatalf("%s unexpectedly raised %s", tool, toolrejection.PythonPathOutsideFoldersCode)
			}
		}
	})

	t.Run("all_three_read_routes_and_measured_advisory_bytes", func(t *testing.T) {
		// Hold tool, outcome, and folder display constant so route differences
		// are proven solely by varying tool reach.
		cases := []struct {
			name      string
			reach     toolreach.Request
			wantRoute string
		}{
			{
				name:      "command_route",
				reach:     toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "cat" }),
				wantRoute: "command",
			},
			{
				name:      "read_route",
				reach:     toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "python3" }),
				wantRoute: "read",
			},
			{
				name:      "attach_route",
				reach:     toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "python3" }),
				wantRoute: "attach",
			},
		}

		renderedByRoute := make(map[string]string, len(cases))
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := toolreach.WithRequest(t.Context(), tc.reach)
				raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
					Summary: &pythonruntime.OutsidePathSummary{
						Attempts: 3,
						Samples: []pythonruntime.OutsidePathSample{
							outsidePathSample("/etc/passwd"),
							outsidePathSample("/var/log/app.log"),
						},
					},
					FolderVars: []string{"repo", "scratch"},
				})
				base := `{"exit_code":0}`
				out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "python", map[string]any{}, base, 1, raised)
				if !facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
					t.Fatalf("expected %s advisory, got codes=%v", toolrejection.PythonPathOutsideFoldersCode, facts.Codes)
				}
				if !strings.HasPrefix(out, base) {
					t.Fatalf("primary output prefix was altered")
				}
				advisory := strings.TrimPrefix(out, base)
				if len(advisory) == 0 {
					t.Fatal("expected non-empty post-invoke advisory")
				}
				t.Logf("route=%s full_advisory_bytes=%d", tc.wantRoute, len(advisory))
				renderedByRoute[tc.wantRoute] = advisory

				fb := facts.FeedbackFor(toolrejection.PythonPathOutsideFoldersCode)
				if fb.Details["python_outside_read_route"] != tc.wantRoute {
					t.Fatalf("read_route detail = %v, want %q", fb.Details["python_outside_read_route"], tc.wantRoute)
				}
				if got, ok := fb.Details["python_outside_attempts"].(int64); !ok || got != 3 {
					t.Fatalf("attempts detail = %#v, want int64(3)", fb.Details["python_outside_attempts"])
				}
				if _, leaked := fb.Details["python_outside_paths_display"]; leaked {
					t.Fatalf("display string should not be duplicated into feedback details: %+v", fb.Details)
				}
			})
		}
		if renderedByRoute["command"] == renderedByRoute["read"] ||
			renderedByRoute["read"] == renderedByRoute["attach"] ||
			renderedByRoute["command"] == renderedByRoute["attach"] {
			t.Fatal("distinct read routes must produce distinct rendered advisories")
		}
	})

	t.Run("managed_command_terminal_stop_with_empty_folders", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "python3" }))
		raised := guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 1,
				Samples:  []pythonruntime.OutsidePathSample{outsidePathSample("/etc/passwd")},
			},
			FolderVars: nil,
		})
		base := `{"exit_code":1}`
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "pytest -q test_a.py"}, base, 1, raised)
		if !facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
			t.Fatalf("expected %s advisory on managed terminal stop", toolrejection.PythonPathOutsideFoldersCode)
		}
		if !strings.HasPrefix(out, base) || len(out) <= len(base) {
			t.Fatal("expected primary output followed by rendered advisory")
		}
		fb := facts.FeedbackFor(toolrejection.PythonPathOutsideFoldersCode)
		if fb.Details["python_outside_read_route"] != "attach" {
			t.Fatalf("read_route detail = %v, want attach", fb.Details["python_outside_read_route"])
		}
	})

	t.Run("managed_command_aggregates_multiple_runs_in_order", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
		first := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 2,
				Samples: []pythonruntime.OutsidePathSample{
					outsidePathSample("/etc/hosts"),
					outsidePathSample("/var/a.log"),
				},
			},
			FolderVars: []string{"api", "web"},
		}
		second := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 2,
				Samples: []pythonruntime.OutsidePathSample{
					outsidePathSample("/var/a.log"),
					outsidePathSample("/opt/b.txt"),
				},
			},
			FolderVars: []string{"api", "web"},
		}
		raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(first).WithPythonOutsidePaths(second)
		base := `{"exit_code":0}`
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "pytest -q test_a.py && pytest -q test_b.py"}, base, 1, raised)
		if !facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
			t.Fatalf("expected %s advisory", toolrejection.PythonPathOutsideFoldersCode)
		}
		if !strings.HasPrefix(out, base) || len(out) <= len(base) {
			t.Fatal("expected primary output followed by rendered advisory")
		}
		fb := facts.FeedbackFor(toolrejection.PythonPathOutsideFoldersCode)
		if got, ok := fb.Details["python_outside_attempts"].(int64); !ok || got != 4 {
			t.Fatalf("aggregated attempts = %#v, want int64(4)", fb.Details["python_outside_attempts"])
		}
	})
}
