package session

import (
	"bytes"
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/sourcenav"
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
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build secretmatch matcher", err)
	mgr.Coordinator.Feedback.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		ScreenText: func(ctx context.Context, _ string, text string) (string, error) {
			return matcher.RedactString(ctx, text), nil
		},
	})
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

// A call that looked through several output folders gets one count for all of
// them; without a folder, or with nothing removed, it gets none.
func TestRemovedOutputIsStatedOncePerCall(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-1"}
	folders := guidance.ToolResultFacts{}.WithOutputFolder("results").WithOutputFolder("jobs").WithOutputFolder("results")
	for _, tc := range []struct {
		facts   guidance.ToolResultFacts
		removed int
		counts  int
		stated  bool
	}{
		{folders, 4, 1, true},
		{folders, 0, 1, false},
		{guidance.ToolResultFacts{}, 4, 0, false},
	} {
		counts := 0
		mgr.ToolPolicy.SetReleasedOutput(func(_ context.Context, sessionID string, listed []string) (int, error) {
			counts++
			if sessionID != sess.ID || !slices.Equal(listed, []string{"results", "jobs"}) {
				t.Fatalf("counted %v of %s", listed, sessionID)
			}
			return tc.removed, nil
		})
		_, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, "command", map[string]any{"command": "ls"}, "listed", 1, tc.facts)
		if counts != tc.counts || facts.HasCode(policycode.OutputFilesRemoved) != tc.stated {
			t.Fatalf("%d removed under %v: counted %d times, stated %v", tc.removed, tc.facts.OutputFolders, counts, !tc.stated)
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
	if !facts.HasCode(policycode.RemotePackageExecutionDestinationDenied) {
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
	if !facts.HasCode(policycode.VerifyUnverifiable) {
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
			if !facts.HasCode(policycode.SandboxBoundaryRefused) {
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
	for _, code := range []policycode.Code{policycode.SandboxBoundaryRefused, policycode.RemotePackageExecutionDestinationDenied, policycode.VerifyUnverifiable} {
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
			gc.PutRejectData(policycode.SandboxTryLoopbackConnect.String(), map[string]any{"port": "8080"})
			result, err := mgr.ToolPolicy.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate without loopback rejection", err)
			if result.Decision != nil && result.Decision.Code.String() == policycode.SandboxTryLoopbackConnect.String() {
				t.Fatal("port alone asserted a loopback rejection")
			}
			gc.ObservedRejectCode = policycode.SandboxTryLoopbackConnect
			result, err = mgr.ToolPolicy.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate typed loopback rejection", err)
			if !result.Enforced || result.Decision == nil || result.Decision.Code.String() != policycode.SandboxTryLoopbackConnect.String() {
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
	if !facts.HasCode(policycode.WeakCredentialLiteral) {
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
	if !facts.HasCode(policycode.WeakCredentialLiteral) {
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
			if facts.HasCode(policycode.WeakCredentialLiteral) != tc.warn {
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
	if !facts.HasCode(policycode.SandboxTryWriteRoot) || !facts.Succeeded() {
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
	if zeroFacts.HasCode(policycode.CommandSettledProcesses) {
		t.Fatalf("count 0 selected COMMAND_SETTLED_PROCESSES: %+v", zeroFacts)
	}
	if zeroOut != baseOutput {
		t.Fatalf("count 0 altered output: %q", zeroOut)
	}

	oneOut, oneFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, SettledProcesses: 1}},
	)
	if !oneFacts.HasCode(policycode.CommandSettledProcesses) || !oneFacts.Succeeded() {
		t.Fatalf("count 1 did not select COMMAND_SETTLED_PROCESSES while preserving outcome: %+v", oneFacts)
	}
	if oneOut == baseOutput {
		t.Fatal("count 1 rendered no guidance")
	}

	twoOut, twoFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, SettledProcesses: 2}},
	)
	if !twoFacts.HasCode(policycode.CommandSettledProcesses) || !twoFacts.Succeeded() {
		t.Fatalf("count 2 did not select COMMAND_SETTLED_PROCESSES while preserving outcome: %+v", twoFacts)
	}

	runningOut, runningFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command_output", map[string]any{"handle": "cmd-1"}, `{"running":true}`, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: true, Running: true, SettledProcesses: 0}},
	)
	if runningFacts.HasCode(policycode.CommandSettledProcesses) || runningOut != `{"running":true}` {
		t.Fatalf("running background job selected COMMAND_SETTLED_PROCESSES: %+v", runningFacts)
	}

	unconfinedOut, unconfinedFacts := mgr.ToolPolicy.AfterTool(
		t.Context(), sess, "command", map[string]any{"command": "run"}, baseOutput, 0,
		guidance.ToolResultFacts{Confine: confine.Observation{Applied: false, SettledProcesses: 1}},
	)
	if unconfinedFacts.HasCode(policycode.CommandSettledProcesses) || unconfinedOut != baseOutput {
		t.Fatalf("unconfined observation selected COMMAND_SETTLED_PROCESSES: %+v", unconfinedFacts)
	}
	t.Logf("RENDER_COUNT_0:\n%s\nRENDER_COUNT_1:\n%s\nRENDER_COUNT_2:\n%s", zeroOut, oneOut, twoOut)
}

func TestSourceNavPoliciesFireThroughPostToolOAR(t *testing.T) {
	// Warm the Go tree-sitter grammar so steady-state 25 ms foreground budget is exercised.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-nav-1"}
	turnCtx := func(turnID, occKey string) context.Context {
		return guidance.WithAdvisoryDeliveryMeta(context.Background(), guidance.AdvisoryDeliveryMeta{
			SessionID:     sess.ID,
			TurnID:        turnID,
			CallerID:      sess.ID,
			OccurrenceKey: occKey,
			Budget:        guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
	}

	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\t_ = x + y\n}\n"
	makeRead := func(invID, turnID string, first, last int) guidance.ToolResultFacts {
		return guidance.ToolResultFacts{
			SourceNav: guidance.SourceNavObservation{
				InvocationID: invID,
				TurnID:       turnID,
				CallerID:     sess.ID,
				Reads: []guidance.SourceNavReadWindow{{
					RootID:      "root-1",
					ViewID:      "view-1",
					Path:        "demo.go",
					Revision:    "rev-1",
					FirstLine:   first,
					LastLine:    last,
					SourceBytes: []byte(goSrc),
				}},
			},
		}
	}

	// 0. Missing genuine turn ID must suppress the optional navigation note cleanly.
	noTurnOut, noTurnFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-noturn", "", 4, 6))
	if noTurnFacts.HasCode(policycode.SourceReadContext) || noTurnOut != "x := 1" {
		t.Fatalf("missing genuine turn ID must suppress optional note: codes=%v out=%q", noTurnFacts.Codes, noTurnOut)
	}

	// 1. Disabled SOURCE_READ_CONTEXT must not emit and must not claim dedup state.
	loopTools := mgr.Coordinator.RuntimeDependencies().LoopDeps().Tools
	loopTools.BeginTurn(sess.ID, "turn-1")
	for _, rule := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if rule.ID == sourcenav.PolicyReadContext {
			rule.Disabled = true
		}
	}
	disOut, disFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-1", "inv-dis"), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-dis", "turn-1", 4, 6))
	if disFacts.HasCode(policycode.SourceReadContext) || disOut != "x := 1" {
		t.Fatalf("disabled policy should not emit: codes=%v out=%q", disFacts.Codes, disOut)
	}

	// Re-enable SOURCE_READ_CONTEXT: next call in the same turn must emit cleanly.
	for _, rule := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if rule.ID == sourcenav.PolicyReadContext {
			rule.Disabled = false
		}
	}
	out, facts := mgr.ToolPolicy.AfterTool(turnCtx("turn-1", "inv-1"), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-1", "turn-1", 4, 6))
	if !facts.HasCode(policycode.SourceReadContext) || !strings.Contains(out, "Outer") {
		t.Fatalf("expected %s with Outer, got codes=%v out=%q", sourcenav.PolicyReadContext, facts.Codes, out)
	}

	// 2. Distinct invocation in SAME turn (turn-1) is deduplicated per unit.
	dupOut, dupFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-1", "inv-2"), sess, "command", map[string]any{"command": "sed -n '3,4p' demo.go"}, "func Outer", 1, makeRead("inv-2", "turn-1", 3, 4))
	if dupFacts.HasCode(policycode.SourceReadContext) || dupOut != "func Outer" {
		t.Fatalf("same-turn distinct invocation must deduplicate unit: codes=%v out=%q", dupFacts.Codes, dupOut)
	}

	// 3. Next turn (turn-2) allows re-emission for the unit (missing_boundary).
	loopTools.EndTurn(sess.ID, "turn-1")
	loopTools.BeginTurn(sess.ID, "turn-2")
	nextOut, nextFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-2", "inv-3"), sess, "command", map[string]any{"command": "sed -n '3,4p' demo.go"}, "func Outer", 1, makeRead("inv-3", "turn-2", 3, 4))
	if !nextFacts.HasCode(policycode.SourceReadContext) || !strings.Contains(nextOut, "3-7") {
		t.Fatalf("next turn should emit missing_boundary note, got codes=%v out=%q", nextFacts.Codes, nextOut)
	}

	// 4. Higher-priority OAR warning (DOOM_LOOP_REPEAT_WARN) suppresses SOURCE_AREA_CONTEXT
	// without claiming the first-area slot, so the next ordinary call still emits it.
	areaRaised := guidance.ToolResultFacts{
		SourceNav: guidance.SourceNavObservation{
			InvocationID: "inv-area-1",
			TurnID:       "turn-3",
			CallerID:     sess.ID,
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID:        "root-1",
				ViewID:        "view-1",
				Dir:           "internal/demo",
				ObservedLines: 12,
				Directory: func(context.Context) guidance.SourceNavDirectory {
					return guidance.SourceNavDirectory{Files: 4, Dirs: 1, Known: true, NearestGuides: []string{"AGENTS.md"}}
				},
			}},
		},
	}
	warnFloor := doomLoopWarnAfter(t, mgr)
	loopTools.EndTurn(sess.ID, "turn-2")
	loopTools.BeginTurn(sess.ID, "turn-3")
	_, doomFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-3", "inv-area-1"), sess, "command", map[string]any{"command": "cat internal/demo/a.go"}, "ok", warnFloor, areaRaised)
	if !doomFacts.HasCode(policycode.DoomLoopRepeatWarn) || doomFacts.HasCode(policycode.SourceAreaContext) {
		t.Fatalf("higher-priority doom warn must supersede area note: codes=%v", doomFacts.Codes)
	}

	// Next eligible call receives SOURCE_AREA_CONTEXT because the suppressed one released its reservation.
	areaRaised.SourceNav.InvocationID = "inv-area-2"
	aOut, aFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-3", "inv-area-2"), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if !aFacts.HasCode(policycode.SourceAreaContext) || !strings.Contains(aOut, "internal/demo") {
		t.Fatalf("expected SOURCE_AREA_CONTEXT after higher-priority suppression, got codes=%v out=%q", aFacts.Codes, aOut)
	}

	// 5. ForgetSession cleans up session state; delayed observation without a new
	//    BeginTurn must NOT resurrect disposed state, while a new BeginTurn allows fresh emission.
	mgr.ToolPolicy.ForgetSession(sess.ID)
	areaRaised.SourceNav.InvocationID = "inv-area-disposed"
	dOut, dFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-3", "inv-area-disposed"), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if dFacts.HasCode(policycode.SourceAreaContext) || dOut != "ok" {
		t.Fatalf("delayed observation after ForgetSession must not resurrect disposed state: codes=%v out=%q", dFacts.Codes, dOut)
	}
	loopTools.BeginTurn(sess.ID, "turn-4")
	areaRaised.SourceNav.InvocationID = "inv-area-3"
	areaRaised.SourceNav.TurnID = "turn-4"
	rOut, rFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-4", "inv-area-3"), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if !rFacts.HasCode(policycode.SourceAreaContext) || !strings.Contains(rOut, "internal/demo") {
		t.Fatalf("expected SOURCE_AREA_CONTEXT after ForgetSession + BeginTurn, got codes=%v out=%q", rFacts.Codes, rOut)
	}

	// 6. Delayed first observation for an unseen older turn A arriving AFTER turn B has
	//    begun and delivered must NOT displace turn B's dedup state, and delayed EndTurn(A)
	//    must NOT disturb turn B.
	loopTools.BeginTurn(sess.ID, "turn-opaque-b")
	b1Out, b1Facts := mgr.ToolPolicy.AfterTool(turnCtx("turn-opaque-b", "inv-b1"), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-b1", "turn-opaque-b", 4, 6))
	if !b1Facts.HasCode(policycode.SourceReadContext) || !strings.Contains(b1Out, "Outer") {
		t.Fatalf("expected initial read note in turn B: codes=%v out=%q", b1Facts.Codes, b1Out)
	}
	// Delayed first observation for turn A (never previously observed) arrives now.
	aOutLate, aFactsLate := mgr.ToolPolicy.AfterTool(turnCtx("turn-opaque-a-never-seen", "inv-a-late"), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-a-late", "turn-opaque-a-never-seen", 4, 6))
	if aFactsLate.HasCode(policycode.SourceReadContext) || aOutLate != "x := 1" {
		t.Fatalf("delayed first observation for non-active turn A must be fenced: codes=%v out=%q", aFactsLate.Codes, aOutLate)
	}
	// Delayed EndTurn for turn A must not release turn B.
	loopTools.EndTurn(sess.ID, "turn-opaque-a-never-seen")
	// Repeat read in turn B must still be deduplicated.
	b2Out, b2Facts := mgr.ToolPolicy.AfterTool(turnCtx("turn-opaque-b", "inv-b2"), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-b2", "turn-opaque-b", 4, 6))
	if b2Facts.HasCode(policycode.SourceReadContext) || b2Out != "x := 1" {
		t.Fatalf("turn B dedup state was displaced by delayed turn A observation/end: codes=%v out=%q", b2Facts.Codes, b2Out)
	}
	loopTools.EndTurn(sess.ID, "turn-opaque-b")

	// 7. Worker child sessions never receive coordinator source navigation notes.
	workerSess := &api.Session{ID: "sess-worker-1", ParentSessionID: "sess-nav-1"}
	wOut, wFacts := mgr.ToolPolicy.AfterTool(turnCtx("turn-1", "inv-w"), workerSess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-w", "turn-1", 4, 6))
	if wFacts.HasCode(policycode.SourceReadContext) || wOut != "x := 1" {
		t.Fatalf("worker session must not emit source nav note: codes=%v out=%q", wFacts.Codes, wOut)
	}
}
