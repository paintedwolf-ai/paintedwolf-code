package toolexecution

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type memoryDirectIPRuntime struct {
	permits map[string]struct {
		req, conf string
	}
	used map[string]bool
}

func (r *memoryDirectIPRuntime) IssuePermit(identity hitl.EffectPermitIdentity, actionDigest, requestDigest, confinementDigest string) {
	if r.permits == nil {
		r.permits = map[string]struct {
			req, conf string
		}{}
	}
	key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest
	r.permits[key] = struct {
		req, conf string
	}{req: requestDigest, conf: confinementDigest}
}

// The spawn fixture holds no reusable authority, so only a permit authorizes it.
func (*memoryDirectIPRuntime) LeaseCovers(string, hitl.DirectIPLease) bool { return false }

func (*memoryDirectIPRuntime) GrantChat(string, hitl.DirectIPLease, string, string, *time.Time) bool {
	return true
}

func (r *memoryDirectIPRuntime) ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest, requestDigest, confinementDigest string) (bool, error) {
	key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest
	if r.used == nil {
		r.used = map[string]bool{}
	}
	if r.used[key] {
		return false, nil
	}
	slot, ok := r.permits[key]
	if !ok {
		return false, nil
	}
	if slot.req != requestDigest || slot.conf != confinementDigest {
		return false, capabilityrequest.ErrString("direct IP permit mismatch")
	}
	r.used[key] = true
	return true, nil
}

func (r *memoryDirectIPRuntime) Authorized(identity hitl.EffectPermitIdentity, actionDigest string) bool {
	key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest
	if r.used[key] {
		return false
	}
	_, ok := r.permits[key]
	return ok
}

func TestConfineRequestForSpawnSelectsDirectIP(t *testing.T) {
	dir := shortTempDir(t)
	rt := &memoryDirectIPRuntime{}
	digest := "action-digest"
	reqDigest := "req-digest"
	confDigest := "conf-digest"
	rt.IssuePermit(hitl.EffectPermitIdentity{SessionID: "sess", ToolCallID: "call-1"}, digest, reqDigest, confDigest)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess",
			ToolCallID: "call-1"},
		Direct: tools.InvocationDirect{DirectIPRequested: true,
			DirectIPAuthorized:        true,
			DirectIPActionDigest:      digest,
			DirectIPRequestDigest:     reqDigest,
			DirectIPConfineDigest:     confDigest,
			DirectIPCapabilityRuntime: rt},
		Local: tools.InvocationLocal{SocksProxyEnv: true},
	}
	req, reject := tools.ConfineRequestForSpawn(t.Context(), tctx, []string{dir})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if req.Egress != confine.EgressDirectIP {
		t.Fatalf("Egress = %v, want EgressDirectIP", req.Egress)
	}
	if req.SocksProxyEnv {
		t.Fatal("SocksProxyEnv must be false under direct IP")
	}
	_, reject = tools.ConfineRequestForSpawn(t.Context(), tctx, []string{dir})
	if reject == nil {
		t.Fatal("expected reject after permit consumption")
	}
}

func TestConfineRequestForSpawnSocksProxyEnv(t *testing.T) {
	dir := shortTempDir(t)
	req, reject := tools.ConfineRequestForSpawn(t.Context(), tools.ToolContext{
		Local: tools.InvocationLocal{SocksProxyEnv: true},
	}, []string{dir})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if !req.SocksProxyEnv {
		t.Fatal("SocksProxyEnv not plumbed onto confine.Request")
	}
	req2, reject := tools.ConfineRequestForSpawn(t.Context(), tools.ToolContext{}, []string{dir})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if req2.SocksProxyEnv {
		t.Fatal("default SocksProxyEnv must be false")
	}
}

func TestParseSocksProxyArg(t *testing.T) {
	ok, reject := capabilityrequest.ParseSocksProxyArg(nil)
	if reject != nil || ok {
		t.Fatalf("nil args = (%v, %v)", ok, reject)
	}
	ok, reject = capabilityrequest.ParseSocksProxyArg(map[string]any{"command": "echo"})
	if reject != nil || ok {
		t.Fatalf("absent = (%v, %v)", ok, reject)
	}
	ok, reject = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": true})
	if reject != nil || !ok {
		t.Fatalf("true = (%v, %v)", ok, reject)
	}
	ok, reject = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": false})
	if reject != nil || ok {
		t.Fatalf("false = (%v, %v)", ok, reject)
	}
	_, reject = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": "yes"})
	if reject == nil || reject.Code != policycode.SandboxSocksProxyInvalid {
		t.Fatalf("non-bool reject = %+v", reject)
	}
}

func TestFinalizeDirectIPForSpawnMismatch(t *testing.T) {
	rt := &memoryDirectIPRuntime{}
	rt.IssuePermit(hitl.EffectPermitIdentity{SessionID: "sess", ToolCallID: "call-1"}, "action", "req", "conf")
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess",
			ToolCallID: "call-1"},
		Direct: tools.InvocationDirect{DirectIPRequested: true,
			DirectIPActionDigest:      "action",
			DirectIPRequestDigest:     "req-OTHER",
			DirectIPConfineDigest:     "conf",
			DirectIPCapabilityRuntime: rt},
	}
	reject := tools.FinalizeDirectIPForSpawn(tctx)
	if reject == nil {
		t.Fatal("expected mismatch reject")
	}
	if reject.Code != policycode.SandboxDirectIpAuthorizationChanged {
		t.Fatalf("reject code = %q", reject.Code)
	}
}

func TestDirectProcessEnvironmentStripsProxyKeys(t *testing.T) {
	base := []string{
		"PATH=/bin",
		"HTTP_PROXY=http://127.0.0.1:9",
		"https_proxy=http://127.0.0.1:9",
		"ALL_PROXY=socks5h://127.0.0.1:9",
		"HOME=/tmp",
	}
	got := confine.ProcessEnvironment(base, confine.Confinement{Network: confine.NetworkDirectIP})
	joined := ""
	for _, e := range got {
		joined += e + "\n"
		if stringsHasProxyKey(e) {
			t.Fatalf("direct process environment retained proxy key: %s", e)
		}
	}
	if !containsEnv(got, "PATH=/bin") || !containsEnv(got, "HOME=/tmp") {
		t.Fatalf("direct process environment lost non-proxy keys: %s", joined)
	}
}

func TestExternalAccessRequiresAppliedDirectIP(t *testing.T) {
	previousBuilder := tools.ExternalAccessBuilder
	t.Cleanup(func() { tools.ExternalAccessBuilder = previousBuilder })

	var captured tools.ExternalAccessBuildInput
	tools.ExternalAccessBuilder = func(in tools.ExternalAccessBuildInput) *api.ExternalAccess {
		captured = in
		return &api.ExternalAccess{}
	}
	out := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Direct: tools.InvocationDirect{DirectIPRequested: true,
			DirectIPDeclared: []string{"api.example"}},
		Effects: tools.InvocationEffects{Out: out},
	}

	tools.CaptureExternalAccess(tctx, nil, false)
	if out.ExternalAccess != nil {
		t.Fatal("a request without applied direct IP must not be reported as direct access")
	}

	tools.CaptureExternalAccess(tctx, nil, true)
	if out.ExternalAccess == nil || !captured.Direct {
		t.Fatal("applied direct IP must be reported")
	}
	if len(captured.DeclaredDestinations) != 1 || captured.DeclaredDestinations[0] != "api.example" {
		t.Fatalf("declared destinations = %v", captured.DeclaredDestinations)
	}
}

func stringsHasProxyKey(entry string) bool {
	for _, key := range confine.ProxyEnvKeys() {
		if strings.HasPrefix(entry, key+"=") {
			return true
		}
	}
	return false
}

func containsEnv(entries []string, want string) bool {
	for _, e := range entries {
		if e == want {
			return true
		}
	}
	return false
}

func TestAwaitDirectIPCapabilityTerminalLifecycleEvents(t *testing.T) {
	cases := []struct {
		name       string
		resp       hitl.CheckpointResponse
		wantCode   policycode.Code
		wantSource string
	}{
		{
			name: "rejected emits human denied lifecycle",
			resp: hitl.CheckpointResponse{
				Status: api.CheckpointStatusRejected,
				Result: &hitl.DecisionResult{Approved: false},
			},
			wantCode:   policycode.SandboxDirectIpDenied,
			wantSource: authzledger.AuthorizationSourceHuman,
		},
		{
			name: "expired emits expiry denied lifecycle",
			resp: hitl.CheckpointResponse{
				Status: api.CheckpointStatusExpired,
			},
			wantCode:   policycode.SandboxApprovalUnavailable,
			wantSource: authzledger.AuthorizationSourceExpiry,
		},
		{
			name: "canceled by user emits user stop lifecycle",
			resp: hitl.CheckpointResponse{
				Status:     api.CheckpointStatusCanceled,
				ResolvedBy: authzledger.ResolvedByUserStop,
			},
			wantCode:   policycode.SandboxApprovalUnavailable,
			wantSource: authzledger.AuthorizationSourceUserStop,
		},
		{
			name: "canceled by host stop emits host stop lifecycle",
			resp: hitl.CheckpointResponse{
				Status:     api.CheckpointStatusCanceled,
				ResolvedBy: authzledger.ResolvedByHostStop,
			},
			wantCode:   policycode.SandboxApprovalUnavailable,
			wantSource: authzledger.AuthorizationSourceHostStop,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.resp
			mgr := &outcomeCheckpointStub{pollResponse: &resp}
			var events []tools.DirectIPLifecycleEvent
			executor := NewExecutor(nil, nil, "implement")
			executor.Approvals.checkpointMgr = mgr
			executor.Capabilities.directIPLifecycle = func(ev tools.DirectIPLifecycleEvent) {
				events = append(events, ev)
			}
			caps := executor.Capabilities
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{
					SessionID:  "sess-direct-ip",
					ToolCallID: "tc-direct-ip",
				},
			}
			review := caps.buildDirectIPApprovalReview(
				t.Context(),
				"command",
				map[string]any{"command": "curl 1.1.1.1"},
				tctx,
				[]string{"1.1.1.1:443"},
			)

			directFact := gate.Fact{
				Gate:   api.GateUnobservedChannel,
				Key:    "boundary.egress",
				Value:  gate.EgressDirectIP,
				Source: "confine",
			}
			approval := &hitl.ApprovalResult{
				Decision: &gate.Decision{
					Primary: api.GateUnobservedChannel,
					Cited:   []gate.Fact{directFact},
				},
			}

			err := caps.awaitDirectIPCapability(t.Context(), review.Action, review.Lease, tctx, approval)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) {
				t.Fatalf("err = %v, want *toolrejection.ToolReject", err)
			}
			if reject.Code != tc.wantCode {
				t.Fatalf("reject.Code = %q (data=%v), want %q", reject.Code, reject.Data, tc.wantCode)
			}
			if len(events) != 1 {
				t.Fatalf("len(events) = %d, want 1 (%+v)", len(events), events)
			}
			if events[0].Phase != tools.DirectIPLifecycleDenied || events[0].AuthorizationSource != tc.wantSource {
				t.Fatalf("event = %+v, want phase=%q source=%q", events[0], tools.DirectIPLifecycleDenied, tc.wantSource)
			}
			if events[0].SessionID != "sess-direct-ip" || events[0].ToolCallID != "tc-direct-ip" || !slices.Equal(events[0].DeclaredDestinations, []string{"1.1.1.1:443"}) {
				t.Fatalf("event identity/destinations = %+v, want session=sess-direct-ip toolCall=tc-direct-ip destinations=[1.1.1.1:443]", events[0])
			}
		})
	}
}

// With networking turned off no person can grant direct IP, so the refusal says so instead of
// reporting a card the host could not build.
func TestDirectIPRefusalNamesTheNetworkTheHostTurnedOff(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	root := t.TempDir()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess", ToolCallID: "call-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
	}
	caps := NewExecutor(nil, nil, "implement").Capabilities
	review := caps.buildDirectIPApprovalReview(t.Context(), "command", map[string]any{"command": "curl 1.1.1.1"}, tctx, nil)

	err := caps.awaitDirectIPCapability(t.Context(), review.Action, review.Lease, tctx, nil)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SandboxDirectIpDenied || reject.Data["reason"] == nil {
		t.Fatalf("err = %v, want %s with its reason", err, policycode.SandboxDirectIpDenied)
	}
}
