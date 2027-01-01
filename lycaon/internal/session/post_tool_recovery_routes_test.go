package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// programState is a command as it is observed after the sandbox refused one of its
// programs something.
type programState struct {
	name     string
	observed confine.Observation
	// advised is set where what the sandbox refused is worth a request for access.
	advised bool
	codes   []policycode.Code
}

// programStates crosses whether the command still runs with how the refused
// program ended. Only the program's failure makes a refusal matter, and only an
// ended command can be done again with more access.
func programStates(refusals confine.SandboxRefusals) []programState {
	boundary := confine.Boundary{Applied: true}
	programs := confine.RefusedPrograms{{Program: "fixture", Commands: []string{"fixture"}, Refusals: refusals}}
	observe := func(context confine.RefusalContext) confine.Observation {
		context.Refusals = refusals
		if context.Running {
			context.RunningHandle = "command-1"
		}
		return confine.AttributeRefusal(boundary, context).Observation
	}
	return []programState{
		{name: "running on", observed: observe(confine.RefusalContext{Running: true})},
		{name: "succeeded, command runs", observed: observe(confine.RefusalContext{Running: true, Programs: &confine.ProgramRefusals{}})},
		{
			name: "failed, command runs", observed: observe(confine.RefusalContext{Running: true, Programs: &confine.ProgramRefusals{Failed: programs}}),
			codes: []policycode.Code{policycode.SandboxRefusedProgramFailed},
		},
		{name: "succeeded", observed: observe(confine.RefusalContext{TerminationReason: confine.TerminationExited, SucceededStages: []string{"fixture"}})},
		{name: "failed", observed: observe(confine.RefusalContext{TerminationReason: confine.TerminationExited, FailedStages: []string{"fixture"}}), advised: true},
		{
			name: "failed, command succeeded", advised: true,
			observed: observe(confine.RefusalContext{TerminationReason: confine.TerminationExited, Programs: &confine.ProgramRefusals{Failed: programs}}),
		},
		{
			name: "stopped", observed: observe(confine.RefusalContext{TerminationReason: "timed_out", CommandLine: "fixture"}),
			codes: []policycode.Code{policycode.SandboxRefusedProgramStopped},
		},
	}
}

func TestSandboxRecoveryRoutesDeclaredCapabilityFacts(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	for _, tc := range []struct {
		name       string
		code       policycode.Code
		capability string
		refusal    confine.SandboxRefusal
	}{
		{"protected read", policycode.SandboxTryReadPath, "read_path", confine.SandboxRefusal{Operation: "file-read-data", Target: "/protected/input", Grant: "/protected/input", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath}},
		{"credential store", policycode.SandboxTryCredentialStore, "credential_store", confine.SandboxRefusal{Operation: "file-read-data", Target: "/Users/person/Library/Keychains/login.keychain-db", Grant: "/Users/person/Library/Keychains/login.keychain-db", Layer: confine.FloorReadCredentialStore, Recovery: confine.RecoverCredentialStore}},
		{"outside write", policycode.SandboxTryWriteRoot, "write_root", confine.SandboxRefusal{Operation: "file-write-data", Target: "/outside/output", Grant: "/outside", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot}},
		{"socket", policycode.SandboxTrySocketPath, "socket_paths", confine.SandboxRefusal{Operation: "network-outbound", Target: "/tmp/service.sock", Grant: "/tmp/service.sock", Recovery: confine.RecoverSocketPath}},
		{"listener", policycode.SandboxTryLocalNetwork, "local_listen", confine.SandboxRefusal{Operation: "network-bind", Target: "local:*:8080", Recovery: confine.RecoverLocalListen}},
		{"outbound port without address", policycode.SandboxTryLocalNetwork, "", confine.SandboxRefusal{Operation: "network-outbound", Target: "remote:*:5432", Recovery: confine.RecoverOutboundPort}},
		{"process control", policycode.SandboxTryProcessControl, "process_control", confine.SandboxRefusal{Operation: "signal", Target: "4121", Recovery: confine.RecoverProcessControl}},
		{"host execution", policycode.SandboxTryHostExecution, "host_execution", confine.SandboxRefusal{Operation: "iokit-open", Target: "AppleUSBHostDevice", Recovery: confine.RecoverHostExecution}},
	} {
		for _, tool := range []string{"command"} {
			for _, state := range programStates(confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{tc.refusal}}) {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, tool, state.name), func(t *testing.T) {
					obs := state.observed
					out, facts := mgr.ToolPolicy.AfterTool(toolreach.WithRequest(t.Context(), toolreach.Offered([]string{tool})), &api.Session{ID: t.Name()}, tool, map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
					out += facts.HostNote
					if !state.advised {
						if !slices.Equal(facts.Codes, state.codes) || strings.Contains(out, "capability_request.") {
							t.Fatalf("codes = %v, want %v, and no request for access: %s", facts.Codes, state.codes, out)
						}
						return
					}
					if !facts.HasCode(tc.code) {
						t.Fatalf("typed refusal lost route %s: %s", tc.code, out)
					}
					contract, known := toolcontract.Lookup(tool)
					canRequest := tc.capability != "" && known && slices.Contains(contract.CapabilityRequestFields(), tc.capability)
					if !canRequest && strings.Contains(out, "capability_request.") {
						t.Fatalf("unsupported or ungrounded request acquired a recipe: %s", out)
					}
					if canRequest && (!strings.Contains(out, "capability_request."+tc.capability) || !strings.Contains(out, "Preserve completed effects")) {
						t.Fatalf("known missing capability lost bounded recovery: %s", out)
					}
					if tc.capability == "" && strings.Contains(out, "capability_request.loopback_connect") {
						t.Fatalf("port-only observation invented a loopback address grant: %s", out)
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
			var refusals []confine.SandboxRefusal
			for i, probe := range probes {
				if mask&(1<<i) != 0 {
					refusals = append(refusals, probe)
				}
			}
			if withListener {
				refusals = append(refusals, listener)
			}
			obs := confinetest.Judged(confine.Observation{
				Applied: true, FailedStages: []string{"python3 -m http.server 8765"},
				Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: refusals},
			})
			_, facts := mgr.ToolPolicy.AfterTool(toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})), &api.Session{ID: t.Name()}, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
			if facts.HasCode(policycode.SandboxTryHostExecution) || facts.HasCode(policycode.SandboxTryCapabilities) {
				t.Errorf("probes %b listener=%v: host execution or a multi-capability recovery delivered", mask, withListener)
			}
			if facts.HasCode(policycode.SandboxTryLocalNetwork) != withListener {
				t.Errorf("probes %b listener=%v: listen recovery delivered=%v", mask, withListener, !withListener)
			}
		}
	}
}

// A running command in which a refused program failed can be read, and is never
// advised to be stopped.
func TestAFailureInARunningJobOffersOnlyItsOutput(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	for offered := 0; offered < 4; offered++ {
		t.Run(fmt.Sprint(offered), func(t *testing.T) {
			names, stops := []string{"command"}, offered&1 != 0
			if offered&2 != 0 {
				names = append(names, "command_output")
			}
			refusals := confine.SandboxRefusals{
				Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{{Operation: "file-read-data", Target: "/protected/input", Grant: "/protected/input", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath}},
			}
			obs := confine.Observation{
				Applied: true, Running: true, RunningHandle: "command-1", Refusals: refusals,
				RefusedFailed: confine.RefusedPrograms{{Program: "devtool", Commands: []string{"devtool --probe"}, Refusals: refusals}},
			}
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names).WithPrograms(func(name string) bool { return stops && name == "kill" }))
			out, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: t.Name()}, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
			out += facts.HostNote
			if !facts.HasCode(policycode.SandboxRefusedProgramFailed) || !strings.Contains(out, "devtool --probe") || !strings.Contains(out, "/protected/input") {
				t.Fatalf("the failure was not named: %s", out)
			}
			assertJobControls(t, "command-1", facts, tools.ToolOffered(ctx, "command_output"), false)
		})
	}
}

func TestOptionalProtectedReadNoticePreservesSuccessfulCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	code := policycode.OptionalProtectedReadWithheld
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
	out += facts.HostNote
	if !facts.Succeeded() || !slices.Equal(facts.Codes, []policycode.Code{code}) || invocation.SettlementIsolation(nil, facts.Codes) != nil {
		t.Fatalf("successful command became an isolation stop: %+v", facts)
	}
	paths, _ := facts.FeedbackFor(code).Details["paths"].([]string)
	if !slices.Equal(paths, []string{path}) || !strings.HasPrefix(out, original) || !strings.Contains(out, path) {
		t.Fatalf("notice lost the command result or its observed path: paths=%v output=%s", paths, out)
	}
	out, facts = mgr.ToolPolicy.AfterTool(ctx, sess, "command", nil, original, 1, raised)
	out += facts.HostNote
	if !facts.Succeeded() || len(facts.Codes) != 0 || out != original {
		t.Fatalf("optional read notice repeated: %+v", facts)
	}
}

const (
	sessionSysVProbeEnv    = "PW_SESSION_SYSV_PROBE"
	sessionSysVPrivateBody = "paintedwolf-sysv"
)

type sessionSysVPrivateResult struct {
	ShmBytesRead string `json:"shm_bytes_read"`
	SemBefore    int    `json:"sem_before"`
	SemAfter     int    `json:"sem_after"`
}

// The probe runs before TestMain, whose own fixtures write outside the sandbox
// and would add refusals that the probe did not cause.
func init() {
	if os.Getenv(sessionSysVProbeEnv) != "private" {
		return
	}
	res, err := runSessionSysVPrivateProbe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(res); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runSessionSysVPrivateProbe() (sessionSysVPrivateResult, error) {
	shmID, err := confinetest.SysVShmCreate(4096)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shmget: %w", err)
	}
	shmRemoved := false
	defer func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	}()
	if err := confinetest.SysVShmWrite(shmID, []byte(sessionSysVPrivateBody)); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm write: %w", err)
	}
	gotBytes, err := confinetest.SysVShmRead(shmID, len(sessionSysVPrivateBody))
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm read: %w", err)
	}
	if err := confinetest.SysVShmRemove(shmID); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm remove: %w", err)
	}
	shmRemoved = true

	semID, err := confinetest.SysVSemCreate()
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("semget: %w", err)
	}
	semRemoved := false
	defer func() {
		if !semRemoved {
			_ = confinetest.SysVSemRemove(semID)
		}
	}()
	semBefore, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem getval before: %w", err)
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("semop +1: %w", err)
	}
	semAfter, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem getval after: %w", err)
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem remove: %w", err)
	}
	semRemoved = true

	return sessionSysVPrivateResult{
		ShmBytesRead: string(gotBytes),
		SemBefore:    semBefore,
		SemAfter:     semAfter,
	}, nil
}

func TestLiveSysVIPCPrivateObjectsEmitNoRefusalsOrCardPlans(t *testing.T) {
	if testing.Short() {
		t.Skip("live confinement fixture requires -short=false")
	}
	var wantWitness confine.RefusalWitness
	switch runtime.GOOS {
	case "darwin":
		wantWitness = confine.WitnessKernel
	case "linux":
		caps, _ := confine.LinuxCapabilities()
		if !caps.Available() {
			t.Fatalf("linux confinement unavailable: %+v", caps)
		}
		wantWitness = confine.WitnessIncomplete
	default:
		t.Skip("darwin or linux sandbox required")
	}
	confinefixture.RequireRefusalReports(t)

	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	f := newCapabilityReviewFixture(t, false)
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: f.checkpoints, Runtime: f.checkpoints.write}

	roots := []string{f.context.ActiveRootPath()}
	if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
		roots = append(roots, coverDir)
	}
	c := &confine.Confinement{
		Roots:   roots,
		Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(c, confine.EgressCommand{
		SessionID:   f.context.Identity.SessionID,
		ProjectID:   f.context.Identity.ProjectID,
		ToolName:    "command",
		CommandLine: "sysv-ipc-probe",
	})
	testutil.FailErr(t, "bind action", err)

	cmd, cleanup, err := confinetest.Command(t.Context(), testBin, testBin, []string{"-test.run=^$"}, *c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(), sessionSysVProbeEnv+"=private")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())

	if runErr != nil {
		t.Fatalf("confined SysV IPC probe failed: %v\nstdout: %s\nstderr: %s\nrefusals: %+v",
			runErr, stdout, stderr.String(), refusals)
	}
	var got sessionSysVPrivateResult
	testutil.FailErr(t, "decode SysV IPC result", json.Unmarshal(stdout, &got))
	if got.ShmBytesRead != sessionSysVPrivateBody {
		t.Fatalf("shm bytes read = %q, want %q", got.ShmBytesRead, sessionSysVPrivateBody)
	}
	if got.SemBefore != 0 || got.SemAfter != 1 {
		t.Fatalf("semaphore values = (%d, %d), want (0, 1)", got.SemBefore, got.SemAfter)
	}
	if refusals.Witness != wantWitness {
		t.Fatalf("refusal witness = %q, want %q", refusals.Witness, wantWitness)
	}
	if len(refusals.Refusals) != 0 || len(refusals.Omitted) != 0 {
		t.Fatalf("expected zero settled refusals, got %+v", refusals)
	}

	stamped := confine.StampRefusal("command", f.context.Identity.SessionID, confine.BoundaryOf(c), confine.RefusalContext{
		TerminationReason: "exited",
		Refusals:          refusals,
	})
	review := command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID:  f.context.Identity.SessionID,
			ProjectID:  f.context.Identity.ProjectID,
			ToolCallID: "sysv-ipc-call",
			ProjectDir: f.context.ActiveRootPath(),
			ToolName:   "command",
			Command:    "sysv-ipc-probe",
		},
		ActionID:    "sysv-ipc-action",
		Observation: stamped.Observation,
	}
	broker.ReviewPathRefusals(t.Context(), review)
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("benign SysV IPC produced %d approval card plans, want 0", len(f.checkpoints.requests))
	}
	review.Observation.FailedStages = []string{"sysv-ipc-probe"}
	review.Observation = confinetest.Judged(review.Observation)
	broker.ReviewPathRefusals(t.Context(), review)
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("empty SysV IPC refusal list produced %d approval card plans even on failed stage, want 0", len(f.checkpoints.requests))
	}

	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}))
	sess := &api.Session{ID: f.context.Identity.SessionID}
	for _, obs := range []confine.Observation{stamped.Observation, review.Observation} {
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
		out += facts.HostNote
		if len(facts.Codes) != 0 {
			t.Fatalf("benign SysV IPC produced recovery guidance codes %v (output=%q), want none", facts.Codes, out)
		}
	}
}

func TestOwnSocketRawPathRefusalRendersReferenceWithoutReview(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	f := newCapabilityReviewFixture(t, false)
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read}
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
		Observation: confinetest.Judged(ownObs),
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
		guidance.ToolResultFacts{Confine: confinetest.Judged(ownObs)},
	)
	out += facts.HostNote
	if !facts.HasCode(policycode.SandboxTrySocketPath) {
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
		guidance.ToolResultFacts{Confine: confinetest.Judged(otherObs)},
	)
	otherOut += otherFacts.HostNote
	if !otherFacts.HasCode(policycode.SandboxTrySocketPath) {
		t.Fatalf("other-chat socket refusal lost SANDBOX_TRY_SOCKET_PATH: codes=%v out=%s", otherFacts.Codes, otherOut)
	}
	if !strings.Contains(otherOut, "capability_request.socket_paths") || strings.Contains(otherOut, "with no approval") {
		t.Fatalf("other-chat socket refusal did not route to socket review:\n%s", otherOut)
	}
}

// One call can carry answered paths, a refusal nobody was asked about and a
// pending snapshot. Each reaches the agent, and an answered path is never
// offered as a request again.
func TestAnsweredPathsReachTheAgentBesideItsOtherObservations(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	write := confine.SandboxRefusal{Operation: "file-write-create", Target: "/outside/output", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot}
	read := confine.SandboxRefusal{Operation: "file-read-data", Target: "/protected/input", Grant: "/protected/input", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath}
	socket := confine.SandboxRefusal{Operation: "network-outbound", Target: "/tmp/service.sock", Grant: "/tmp/service.sock", Recovery: confine.RecoverSocketPath}
	answer := func(refusal confine.SandboxRefusal, answer confine.AccessReviewAnswer, direction string) confine.AccessReview {
		return confine.AccessReview{Access: refusal.ReviewAccess(), Path: refusal.ReviewPath(), Answer: answer, Guidance: direction}
	}
	for _, tc := range []struct {
		name    string
		reviews []confine.AccessReview
		code    policycode.Code
		text    []string
	}{
		{"approved write and read", []confine.AccessReview{answer(write, confine.AccessApproved, ""), answer(read, confine.AccessApproved, "")},
			policycode.SandboxAccessApproved, []string{write.ReviewPath(), read.ReviewPath(), "Try the remaining work again"}},
		{"approved write, declined read", []confine.AccessReview{answer(write, confine.AccessApproved, ""), answer(read, confine.AccessDeclined, "")},
			policycode.SandboxAccessApproved, []string{"Reads of " + read.ReviewPath() + " were declined"}},
		{"declined with direction", []confine.AccessReview{answer(write, confine.AccessDeclined, "Use the project folder."), answer(read, confine.AccessDeclined, "")},
			policycode.SandboxAccessDeclined, []string{write.ReviewPath(), read.ReviewPath(), "Use the project folder."}},
		{"pending write and read", []confine.AccessReview{answer(write, confine.AccessPending, ""), answer(read, confine.AccessPending, "")},
			policycode.SandboxAccessPending, []string{write.ReviewPath(), read.ReviewPath(), "awaiting approval", "still open with no answer yet"}},
		{"declined write, pending read", []confine.AccessReview{answer(write, confine.AccessDeclined, ""), answer(read, confine.AccessPending, "")},
			policycode.SandboxAccessDeclined, []string{"Writes to " + write.ReviewPath() + " were declined", "Reads of " + read.ReviewPath() + " are still awaiting approval"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raised := guidance.ToolResultFacts{}.WithFeedback(policycode.SnapshotProgramRunning, map[string]any{
				"snapshot_program_running": true, "snapshot_written": false, "env_var": "APP_SNAPSHOT", "path": "/scratch/snapshot.png",
				"live_command_handles": []string{"cmd-1"},
			}, nil)
			raised.Confine = confinetest.Judged(confine.Observation{
				Applied: true, FailedStages: []string{"build"}, Reviews: tc.reviews,
				Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{write, read, socket}},
			})
			out, facts := mgr.ToolPolicy.AfterTool(toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"})),
				&api.Session{ID: t.Name()}, "command", map[string]any{}, "{}", 1, raised)
			out += facts.HostNote
			for _, code := range []policycode.Code{tc.code, policycode.SandboxTrySocketPath, policycode.SnapshotProgramRunning} {
				if !facts.HasCode(code) {
					t.Errorf("the result lost %s: %s", code, out)
				}
			}
			for _, field := range []string{"capability_request.write_root", "capability_request.read_path"} {
				if strings.Contains(out, field) {
					t.Errorf("an answered path is requested again through %s: %s", field, out)
				}
			}
			for _, want := range tc.text {
				if !strings.Contains(out, want) {
					t.Errorf("the result lost %q: %s", want, out)
				}
			}
		})
	}
}

func TestAfterToolDeliversEveryUnlistedValueAndWebPageObservation(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "python", "fetch_url"}))
	sess := &api.Session{ID: t.Name()}

	raised := guidance.ToolResultFacts{}.
		WithFeedback(policycode.RecordsValueUnknown, map[string]any{
			"database_relation":       "messages",
			"database_column":         "kind",
			"database_allowed_values": []string{"user", "assistant", "tool"},
		}, nil).
		WithFeedback(policycode.RecordsValueUnknown, map[string]any{
			"database_relation":       "messages",
			"database_column":         "kind",
			"database_allowed_values": []string{"user", "assistant", "tool"},
		}, nil).
		WithFeedback(policycode.RecordsValueUnknown, map[string]any{
			"database_relation":       "messages",
			"database_column":         "role",
			"database_allowed_values": []string{"user", "assistant", "system"},
		}, nil)

	out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{}, "{}", 1, raised)
	out += facts.HostNote
	if !facts.HasCode(policycode.RecordsValueUnknown) {
		t.Fatalf("missing RECORDS_VALUE_UNKNOWN in facts: %v", facts.Codes)
	}
	if got := strings.Count(out, "Code: RECORDS_VALUE_UNKNOWN"); got != 2 {
		t.Fatalf("expected 2 deduplicated RECORDS_VALUE_UNKNOWN notices, got %d:\n%s", got, out)
	}
	for _, want := range []string{
		"`kind` in `messages`",
		"Compare `kind` with one of these values: user, assistant, tool.",
		"`role` in `messages`",
		"Compare `role` with one of these values: user, assistant, system.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}

	pages := guidance.ToolResultFacts{}.
		WithFeedback(policycode.HttpRequestWebPage, map[string]any{
			"host": "first.example.test", "bytes": "1200", "content_type": "text/html",
		}, &api.FeedbackSubject{Kind: "host", ID: "first.example.test"}).
		WithFeedback(policycode.HttpRequestWebPage, map[string]any{
			"host": "second.example.test", "bytes": "2400", "content_type": "text/html",
		}, &api.FeedbackSubject{Kind: "host", ID: "second.example.test"})
	pageOut, pageFacts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{}, "{}", 1, pages)
	pageOut += pageFacts.HostNote
	if !pageFacts.HasCode(policycode.HttpRequestWebPage) {
		t.Fatalf("missing HTTP_REQUEST_WEB_PAGE in facts: %v", pageFacts.Codes)
	}
	for _, want := range []string{"first.example.test", "second.example.test"} {
		if !strings.Contains(pageOut, want) {
			t.Fatalf("web page output missing %q:\n%s", want, pageOut)
		}
	}
}
