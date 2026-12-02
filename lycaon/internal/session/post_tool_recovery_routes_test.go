package session

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSandboxRecoveryRoutesDeclaredCapabilityFacts(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	for _, tc := range []struct {
		name, code, capability string
		refusal                confine.SandboxRefusal
	}{
		{"protected read", "SANDBOX_TRY_READ_PATH", "read_path", confine.SandboxRefusal{Operation: "file-read-data", Target: "/protected/input", Grant: "/protected/input", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath}},
		{"credential store", "SANDBOX_TRY_CREDENTIAL_STORE", "credential_store", confine.SandboxRefusal{Operation: "file-read-data", Target: "/Users/person/Library/Keychains/login.keychain-db", Grant: "/Users/person/Library/Keychains/login.keychain-db", Layer: confine.FloorReadCredentialStore, Recovery: confine.RecoverCredentialStore}},
		{"outside write", "SANDBOX_TRY_WRITE_ROOT", "write_root", confine.SandboxRefusal{Operation: "file-write-data", Target: "/outside/output", Grant: "/outside", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot}},
		{"socket", "SANDBOX_TRY_SOCKET_PATH", "socket_paths", confine.SandboxRefusal{Operation: "network-outbound", Target: "/tmp/service.sock", Grant: "/tmp/service.sock", Recovery: confine.RecoverSocketPath}},
		{"listener", "SANDBOX_TRY_LOCAL_NETWORK", "local_listen", confine.SandboxRefusal{Operation: "network-bind", Target: "local:*:8080", Recovery: confine.RecoverLocalListen}},
		{"outbound port without address", "SANDBOX_TRY_LOCAL_NETWORK", "", confine.SandboxRefusal{Operation: "network-outbound", Target: "remote:*:5432", Recovery: confine.RecoverOutboundPort}},
		{"process control", "SANDBOX_TRY_PROCESS_CONTROL", "process_control", confine.SandboxRefusal{Operation: "signal", Target: "4121", Recovery: confine.RecoverProcessControl}},
		{"host execution", "SANDBOX_TRY_HOST_EXECUTION", "host_execution", confine.SandboxRefusal{Operation: "iokit-open", Target: "AppleUSBHostDevice", Recovery: confine.RecoverHostExecution}},
	} {
		for _, tool := range []string{"command", "verify"} {
			for _, state := range []string{"running", "failed", "succeeded"} {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, tool, state), func(t *testing.T) {
					obs := confine.Observation{Applied: true, Running: state == "running", Refusals: confine.SandboxRefusals{
						Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{tc.refusal},
					}}
					if state == "failed" {
						obs.FailedStages = []string{"fixture"}
					}
					out, facts := mgr.ToolPolicy.AfterTool(toolreach.WithRequest(t.Context(), toolreach.Offered([]string{tool})), &api.Session{ID: t.Name()}, tool, map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
					if state == "succeeded" {
						if facts.HasCode(tc.code) {
							t.Fatalf("absorbed refusal acquired retry guidance: %s", out)
						}
						return
					}
					if !facts.HasCode(tc.code) {
						t.Fatalf("typed refusal lost route %s: %s", tc.code, out)
					}
					contract, known := toolcontract.Lookup(tool)
					canRequest := tc.capability != "" && known && slices.Contains(contract.CapabilityRequestFields(), tc.capability)
					if state == "failed" && !canRequest && strings.Contains(out, "Fix:") {
						t.Fatalf("unsupported or ungrounded request acquired a recipe: %s", out)
					}
					if canRequest && (!strings.Contains(out, "capability_request."+tc.capability) || !strings.Contains(out, "Preserve completed effects")) {
						t.Fatalf("known missing capability lost bounded recovery: %s", out)
					}
					if tc.capability == "" && strings.Contains(out, "capability_request.loopback_connect") {
						t.Fatalf("port-only observation invented a loopback address grant: %s", out)
					}
					if state == "running" && !strings.Contains(out, "Do not start replacement work while this job is running") {
						t.Fatalf("recovery bypassed the running job: %s", out)
					}
				})
			}
		}
	}
}

// Invariant I10, delivery half: refusals that withhold interface state route
// to no recovery (confine's routing invariant), so whatever mix of them a
// program trips, no host execution is recommended, and a reported listener
// still delivers the listen recovery beside them.
func TestInterfaceStateRefusalsNeverRecommendHostExecution(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	probes := []confine.SandboxRefusal{
		{Operation: "system-socket", Target: "domain:32 type:2 protocol:2", Process: "Python", Count: 1, Recovery: confine.RecoverNone},
		{Operation: "system-info", Target: "net.link.addr", Process: "Python", Count: 1, Recovery: confine.RecoverNone},
		{Operation: "system-socket", Target: "domain:17 type:3 protocol:0", Process: "node", Count: 1, Recovery: confine.RecoverNone},
	}
	listener := confine.SandboxRefusal{Operation: "network-bind", Target: "local:*:8765", Process: "Python", Count: 1, Recovery: confine.RecoverLocalListen}
	for mask := 1; mask < 1<<len(probes); mask++ {
		for _, withListener := range []bool{false, true} {
			for _, running := range []bool{false, true} {
				var refusals []confine.SandboxRefusal
				for i, probe := range probes {
					if mask&(1<<i) != 0 {
						refusals = append(refusals, probe)
					}
				}
				if withListener {
					refusals = append(refusals, listener)
				}
				obs := confine.Observation{Applied: true, Running: running, Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: refusals}}
				if !running {
					obs.FailedStages = []string{"python3 -m http.server 8765"}
				}
				_, facts := mgr.ToolPolicy.AfterTool(toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})), &api.Session{ID: t.Name()}, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
				if facts.HasCode("SANDBOX_TRY_HOST_EXECUTION") || facts.HasCode("SANDBOX_TRY_CAPABILITIES") {
					t.Errorf("probes %b listener=%v running=%v: host execution or a multi-capability recovery delivered", mask, withListener, running)
				}
				if facts.HasCode("SANDBOX_TRY_LOCAL_NETWORK") != withListener {
					t.Errorf("probes %b listener=%v running=%v: listen recovery delivered=%v", mask, withListener, running, !withListener)
				}
			}
		}
	}
}

func TestSandboxRecoveryPreservesRunningJobDependency(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	for offered := 0; offered < 4; offered++ {
		t.Run(fmt.Sprint(offered), func(t *testing.T) {
			names := []string{"command"}
			for _, control := range []struct {
				name string
				mask int
			}{{"command_stop", 1}, {"command_output", 2}} {
				if offered&control.mask != 0 {
					names = append(names, control.name)
				}
			}
			obs := confine.Observation{Applied: true, Running: true, Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{{Operation: "file-read-data", Target: "/protected/input", Grant: "/protected/input", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath}},
			}}
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names))
			out, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: t.Name()}, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
			if !facts.HasCode("SANDBOX_TRY_READ_PATH") || !strings.Contains(out, "Do not start replacement work while this job is running") {
				t.Fatalf("running refusal lost its dependency: %s", out)
			}
			for _, control := range []string{"command_stop", "command_output"} {
				if strings.Contains(out, control) != tools.ToolOffered(ctx, control) {
					t.Errorf("control %s contradicts frozen offered schemas: %s", control, out)
				}
			}
		})
	}
}

func TestOptionalProtectedReadNoticePreservesSuccessfulCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	const code = "OPTIONAL_PROTECTED_READ_WITHHELD"
	const original = `{"exit":0}`
	const path = "/fixture/preferences"
	sess := &api.Session{ID: t.Name()}
	raised := guidance.ToolResultFacts{CommandExitedZero: true, Confine: confine.Observation{
		Applied: true,
		Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
			{Operation: "file-read-data", Target: path, Grant: path, Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath},
		}},
	}}
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}))
	out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", nil, original, 1, raised)
	if !facts.Succeeded() || !slices.Equal(facts.Codes, []string{code}) || invocation.SettlementIsolation(nil, facts.Codes) != nil {
		t.Fatalf("successful command became an isolation stop: %+v", facts)
	}
	paths, _ := facts.FeedbackFor(code).Details["paths"].([]string)
	if !slices.Equal(paths, []string{path}) || !strings.HasPrefix(out, original) || !strings.Contains(out, path) {
		t.Fatalf("notice lost the command result or its observed path: paths=%v output=%s", paths, out)
	}
	out, facts = mgr.ToolPolicy.AfterTool(ctx, sess, "command", nil, original, 1, raised)
	if !facts.Succeeded() || len(facts.Codes) != 0 || out != original {
		t.Fatalf("optional read notice repeated: %+v", facts)
	}
}

func TestOwnSocketRawPathRefusalRendersReferenceWithoutReview(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	f := newCapabilityReviewFixture(t, false)
	broker := &WriteRootCheckpointBroker{Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read}
	const sockPath = "/tmp/scratch/app.sock"
	wantRef, wantURL := confine.SocketEndpointReferences(sockPath)

	// Same-chat own-socket access with zero refusals produces zero cards and zero recovery codes.
	okObs := confine.Observation{Applied: true}
	broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID: "chat-a", ToolCallID: "call-ok", ToolName: "command", Command: "curl",
		},
		Observation: okObs,
	})
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("same-chat own-socket success raised %d review cards", len(f.checkpoints.requests))
	}
	_, okFacts := mgr.ToolPolicy.AfterTool(
		toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})),
		&api.Session{ID: "chat-a"}, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: okObs},
	)
	if len(okFacts.Codes) != 0 {
		t.Fatalf("same-chat own-socket success emitted codes %v", okFacts.Codes)
	}

	// Same-chat raw-path refusal to an OwnSockets path emits the reference without review and zero cards.
	ownObs := confine.Observation{
		Applied:      true,
		FailedStages: []string{"curl --unix-socket " + sockPath + " http://localhost/health"},
		Refusals: confine.SandboxRefusals{
			Witness: confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{{
				Operation:                   "network-outbound",
				Target:                      sockPath,
				Process:                     "curl",
				Count:                       1,
				Recovery:                    confine.RecoverSocketPath,
				Grant:                       sockPath,
				OwnSocketReferenceAvailable: true,
				OwnSocketReference:          wantRef,
			}},
		},
	}
	broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID: "chat-a", ToolCallID: "call-own-raw", ToolName: "command", Command: "curl",
		},
		Observation: ownObs,
	})
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("own-socket raw-path refusal raised %d review cards", len(f.checkpoints.requests))
	}
	out, facts := mgr.ToolPolicy.AfterTool(
		toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})),
		&api.Session{ID: t.Name()},
		"command",
		map[string]any{},
		"{}",
		1,
		guidance.ToolResultFacts{Confine: ownObs},
	)
	if !facts.HasCode("SANDBOX_TRY_SOCKET_PATH") {
		t.Fatalf("expected SANDBOX_TRY_SOCKET_PATH, got codes=%v out=%s", facts.Codes, out)
	}
	for _, want := range []string{wantRef, wantURL, "with no approval"} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered own-socket recovery missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{"capability_request.socket_paths", "macOS", "Darwin", "Linux", "Seatbelt"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("rendered own-socket recovery must not contain %q:\n%s", forbidden, out)
		}
	}

	// Another chat's raw-path refusal to the same path is not an own-socket reference and routes to socket review.
	otherObs := confine.Observation{
		Applied:      true,
		FailedStages: []string{"curl --unix-socket " + sockPath + " http://localhost/health"},
		Refusals: confine.SandboxRefusals{
			Witness: confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{{
				Operation: "network-outbound",
				Target:    sockPath,
				Process:   "curl",
				Count:     1,
				Recovery:  confine.RecoverSocketPath,
				Grant:     sockPath,
			}},
		},
	}
	otherOut, otherFacts := mgr.ToolPolicy.AfterTool(
		toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})),
		&api.Session{ID: "chat-b"},
		"command",
		map[string]any{},
		"{}",
		1,
		guidance.ToolResultFacts{Confine: otherObs},
	)
	if !otherFacts.HasCode("SANDBOX_TRY_SOCKET_PATH") {
		t.Fatalf("other-chat socket refusal lost SANDBOX_TRY_SOCKET_PATH: codes=%v out=%s", otherFacts.Codes, otherOut)
	}
	if !strings.Contains(otherOut, "capability_request.socket_paths") || strings.Contains(otherOut, "with no approval") {
		t.Fatalf("other-chat socket refusal did not route to socket review:\n%s", otherOut)
	}
}
