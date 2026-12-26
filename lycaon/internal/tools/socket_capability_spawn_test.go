package tools

import (
	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/policycode"

	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSocketDayGrantOfferIdentity(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Scope: hitl.ActionScope{
			SessionID: "sess-sock",
		},
	}
	grant := confine.SocketGrant{ApprovedPath: "/tmp/svc.sock", ResolvedPath: "/private/tmp/svc.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	day, task := offers[0], offers[1]
	if day.ID == task.ID {
		t.Fatal("day and task socket offers must never share an id")
	}
	if !strings.HasPrefix(day.ID, "grant_") || !strings.HasPrefix(task.ID, "grant_") {
		t.Fatalf("socket lease ids must carry the uniform grant_ prefix: %q %q", day.ID, task.ID)
	}
	if day.TTLSeconds != hitl.DayRungTTLSeconds || day.Grant.TTLSeconds != hitl.DayRungTTLSeconds {
		t.Fatalf("day rung ttl = %d/%d want %d", day.TTLSeconds, day.Grant.TTLSeconds, hitl.DayRungTTLSeconds)
	}
	if day.Rung != hitl.ApprovalRungDay || task.Rung != hitl.ApprovalRungChat {
		t.Fatal("task rung must be the recommended face on this axis")
	}
	if day.Scope != hitl.ApprovalGrantScopeChat {
		t.Fatalf("day rung scope = %s want task (axis cap)", day.Scope)
	}
	if day.ExpiresWhen != hitl.ExpiresIn1DayOrChatDeleted {
		t.Fatalf("task-capped day rung expiry copy = %q", day.ExpiresWhen)
	}
	for _, offer := range []hitl.ApprovalGrantOffer{day, task} {
		if len(offer.Authority) != 1 || offer.Authority[0].Kind != hitl.AuthorityGrant {
			t.Fatalf("%s authority = %+v, want typed socket task authority", offer.Rung, offer.Authority)
		}
		if offer.Authority[0].Grant == nil || offer.Authority[0].Grant.ID != offer.ID {
			t.Fatalf("%s authority grant does not match offer: %+v", offer.Rung, offer.Authority[0].Grant)
		}
	}
	if !offers[2].Disabled {
		t.Fatal("project socket offer must be disabled without project identity")
	}
}

func TestSocketDayRungRidesProjectWhileDurableRungStaysTask(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-sock",
			ProjectID:  "proj-sock",
			ProjectDir: "/tmp/proj",
		},
	}
	grant := confine.SocketGrant{ApprovedPath: "/tmp/svc.sock", ResolvedPath: "/private/tmp/svc.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if len(offers) != 3 {
		t.Fatalf("socket offers = %d, want day, task, and project: %+v", len(offers), offers)
	}
	day, task := offers[0], offers[1]
	if day.Scope != hitl.ApprovalGrantScopeProject || day.TTLSeconds != hitl.DayRungTTLSeconds {
		t.Fatalf("day rung = scope %s ttl %d, want project scope", day.Scope, day.TTLSeconds)
	}
	if day.Grant.ChatSessionID != "" {
		t.Fatalf("project day rung still bound to a task: %q", day.Grant.ChatSessionID)
	}
	if task.Scope != hitl.ApprovalGrantScopeChat || task.TTLSeconds != 0 {
		t.Fatalf("durable rung = scope %s ttl %d, want an unbounded task lease", task.Scope, task.TTLSeconds)
	}
	if day.ID == task.ID {
		t.Fatal("day and task socket offers must never share an id")
	}
	if day.Grant.ProjectID != "proj-sock" {
		t.Fatalf("project day grant project_id = %q", day.Grant.ProjectID)
	}
	// The day lease preserves the reviewed subject.
	if day.Grant.Predicate.Pattern != task.Grant.Predicate.Pattern {
		t.Fatalf("day rung changed subject: %q vs %q",
			day.Grant.Predicate.Pattern, task.Grant.Predicate.Pattern)
	}
	if day.Grant.Witness != task.Grant.Witness {
		t.Fatal("day rung dropped the boundary witness the task rung was reviewed under")
	}
	if len(day.Authority) != 1 || day.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("project day authority = %+v, want durable socket grant", day.Authority)
	}
	durable := day.Authority[0].Grant
	if durable == nil || durable.Predicate.Category != hitl.ApprovalGrantCategorySocketPath ||
		durable.Predicate.Socket == nil || len(durable.Predicate.Socket.Targets) != 1 ||
		durable.Predicate.Socket.Targets[0].ApprovedPath != grant.ApprovedPath || durable.Predicate.Socket.Targets[0].ResolvedPath != grant.ResolvedPath {
		t.Fatalf("project day durable grant = %+v", durable)
	}
	if durable.ProjectID != action.Scope.ProjectID || durable.ProjectDir != action.Scope.ProjectDir ||
		day.Authority[0].TTLSeconds != hitl.DayRungTTLSeconds {
		t.Fatalf("project day durable scope = %+v", day.Authority[0])
	}
	if len(task.Authority) != 1 || task.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("task authority = %+v, want task runtime", task.Authority)
	}
}

func TestSocketDayRungRidesIdentityWithoutFolder(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Scope: hitl.ActionScope{
			SessionID: "sess-sock",
			ProjectID: "proj-sock",
		},
	}
	grant := confine.SocketGrant{ApprovedPath: "/tmp/svc.sock", ResolvedPath: "/private/tmp/svc.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if offers[0].Scope != hitl.ApprovalGrantScopeProject || offers[0].Grant.ProjectID != "proj-sock" {
		t.Fatalf("no-folder socket day = %+v, want project identity", offers[0])
	}
}

func TestSocketDayRungStaysTaskWithoutProjectIdentity(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-sock",
			ProjectDir: "/tmp/proj",
		},
	}
	grant := confine.SocketGrant{ApprovedPath: "/tmp/svc.sock", ResolvedPath: "/private/tmp/svc.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if offers[0].Scope != hitl.ApprovalGrantScopeChat {
		t.Fatalf("folder-only socket day = %+v, want task", offers[0])
	}
}

type memorySocketRuntime struct {
	task    []confine.SocketGrant
	permits map[identitykey.Key]confine.SocketGrant
	used    map[identitykey.Key]bool
}

func (r *memorySocketRuntime) AppliedGrants(string) []confine.SocketGrant {
	return append([]confine.SocketGrant(nil), r.task...)
}

func (r *memorySocketRuntime) AuthorizedGrants(_ string, identity hitl.EffectPermitIdentity, actionDigest string, requested []confine.SocketGrant) []confine.SocketGrant {
	if !identity.Valid() || len(requested) == 0 {
		return nil
	}
	out := make([]confine.SocketGrant, 0, len(requested))
	for _, g := range requested {
		matchedTask := false
		for _, tg := range r.task {
			if tg.ApprovedPath == g.ApprovedPath && tg.ResolvedPath == g.ResolvedPath && tg.Binding.Key() == g.Binding.Key() {
				out = append(out, tg)
				matchedTask = true
				break
			}
		}
		if matchedTask {
			continue
		}
		if key, err := hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), g); err == nil && !r.used[key] {
			if _, ok := r.permits[key]; ok {
				out = append(out, g)
			}
		}
	}
	return out
}

func (r *memorySocketRuntime) GrantChat(_ string, g confine.SocketGrant, _, _, _ string, _ *time.Time) bool {
	r.task = append(r.task, g)
	return true
}

func (r *memorySocketRuntime) IssuePermit(_ string, identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) {
	key, err := hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), g)
	if err != nil {
		return
	}
	if r.permits == nil {
		r.permits = map[identitykey.Key]confine.SocketGrant{}
	}
	r.permits[key] = g
}

func (r *memorySocketRuntime) ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) (bool, error) {
	key, err := hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), g)
	if err != nil {
		return false, err
	}
	if r.used == nil {
		r.used = map[identitykey.Key]bool{}
	}
	if r.used[key] {
		return false, nil
	}
	if _, ok := r.permits[key]; !ok {
		return false, nil
	}
	r.used[key] = true
	return true, nil
}

// A resolved capability request without a host permit never reaches the
// confine request: sockets and direct IP each refuse with their typed code,
// and a request with neither carries no socket or direct-IP facts.
type emptyDirectIPRuntime struct{}

func (emptyDirectIPRuntime) IssuePermit(hitl.EffectPermitIdentity, string, string, string) {}
func (emptyDirectIPRuntime) ConsumePermit(hitl.EffectPermitIdentity, string, string, string) (bool, error) {
	return false, nil
}
func (emptyDirectIPRuntime) Authorized(hitl.EffectPermitIdentity, string) bool { return false }
func (emptyDirectIPRuntime) LeaseCovers(string, hitl.DirectIPLease) bool       { return false }

func TestConfineRequestForSpawnIgnoresForgedRawRequest(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "s.sock")
	_ = listenUnixSocket(t, sock)
	g, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "ResolveSocketRequest", err)
	ctx, scope := socketref.WithScope(t.Context())
	defer scope.Close()
	g, err = confine.CaptureSocketGrant(ctx, g)
	testutil.FailErr(t, "capture socket", err)
	identity := InvocationIdentity{SessionID: "sess", ToolCallID: "call-1"}
	sockets := &memorySocketRuntime{}

	tctx := ToolContext{Identity: identity}
	req, reject := ConfineRequestForSpawn(ctx, tctx, []string{dir})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(req.SocketGrants) != 0 || req.Egress == confine.EgressDirectIP {
		t.Fatalf("request without permits carries socket or direct facts: %+v", req)
	}

	tctx.Socket = InvocationSocket{
		SocketGrants: []confine.SocketGrant{g}, SocketActionDigest: "action-digest", SocketCapabilityRuntime: sockets,
	}
	if _, reject := ConfineRequestForSpawn(ctx, tctx, []string{dir}); reject == nil || reject.Code != policycode.SandboxSocketPermitRequired {
		t.Fatalf("socket without a permit = %+v, want %s", reject, policycode.SandboxSocketPermitRequired)
	}

	tctx.Socket = InvocationSocket{}
	tctx.Direct = InvocationDirect{
		DirectIPRequested: true, DirectIPActionDigest: "action-digest", DirectIPRequestDigest: "request",
		DirectIPConfineDigest: "confinement", DirectIPCapabilityRuntime: emptyDirectIPRuntime{},
	}
	if _, reject := ConfineRequestForSpawn(ctx, tctx, []string{dir}); reject == nil || reject.Code != policycode.SandboxDirectIpAuthorizationChanged {
		t.Fatalf("direct IP without a permit = %+v, want %s", reject, policycode.SandboxDirectIpAuthorizationChanged)
	}
}

func TestConfineRequestForSpawnConsumesPermit(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "s.sock")
	_ = listenUnixSocket(t, sock)

	g, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "ResolveSocketRequest", err)
	ctx, scope := socketref.WithScope(t.Context())
	defer scope.Close()
	g, err = confine.CaptureSocketGrant(ctx, g)
	testutil.FailErr(t, "capture reviewed socket", err)

	rt := &memorySocketRuntime{}
	digest := "action-digest"
	rt.IssuePermit((hitl.EffectPermitIdentity{SessionID: "sess", ToolCallID: "call-1"}).SessionID, hitl.EffectPermitIdentity{SessionID: "sess", ToolCallID: "call-1"}, digest, g)

	tctx := ToolContext{
		Identity: InvocationIdentity{SessionID: "sess",
			ToolCallID: "call-1"},
		Socket: InvocationSocket{SocketGrants: []confine.SocketGrant{g},
			SocketActionDigest:      digest,
			SocketCapabilityRuntime: rt},
	}
	req, reject := ConfineRequestForSpawn(ctx, tctx, []string{dir})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(req.SocketGrants) != 1 || req.SocketGrants[0].ResolvedPath != g.ResolvedPath {
		t.Fatalf("SocketGrants = %#v, want %#v", req.SocketGrants, g)
	}
	_, reject = ConfineRequestForSpawn(ctx, tctx, []string{dir})
	if reject == nil {
		t.Fatal("expected reject after permit consumption")
	}
	if reject.Code != policycode.SandboxSocketPermitRequired {
		t.Fatalf("reject code = %q, want SANDBOX_SOCKET_PERMIT_REQUIRED", reject.Code)
	}
}

func TestMemorySocketRuntimeInvalidOnceIdentityAndIndependentTaskGrants(t *testing.T) {
	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "svc.sock")
	_ = listenUnixSocket(t, sockPath)
	g, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "ResolveSocketRequest", err)

	rt := &memorySocketRuntime{}
	validID := hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "call-1"}
	invalidID := hitl.EffectPermitIdentity{}

	// Invalid one-shot identity or empty action digest fails closed for one-shot permits.
	rt.IssuePermit("sess-1", invalidID, "digest", g)
	if ok, err := rt.ConsumePermit(invalidID, "digest", g); ok || err == nil {
		t.Fatalf("ConsumePermit(invalidID) = (%v, %v), want (false, error)", ok, err)
	}
	rt.IssuePermit("sess-1", validID, "", g)
	if ok, err := rt.ConsumePermit(validID, "", g); ok || err == nil {
		t.Fatalf("ConsumePermit(empty digest) = (%v, %v), want (false, error)", ok, err)
	}
	if got := rt.AuthorizedGrants("sess-1", validID, "", []confine.SocketGrant{g}); len(got) != 0 {
		t.Fatalf("AuthorizedGrants without task or valid once permit = %#v, want empty", got)
	}

	// Independent task grants still apply for a valid identity when the one-shot key is invalid;
	// an invalid identity returns nil, matching production AuthorizedGrants.
	rt.GrantChat("sess-1", g, "sess-1", "test", "allow", nil)
	if got := rt.AuthorizedGrants("sess-1", validID, "", []confine.SocketGrant{g}); len(got) != 1 {
		t.Fatalf("AuthorizedGrants(validID, task grant, empty digest) = %#v, want 1 grant", got)
	}
	if got := rt.AuthorizedGrants("sess-1", invalidID, "digest", []confine.SocketGrant{g}); len(got) != 0 {
		t.Fatalf("AuthorizedGrants(invalidID, task grant) = %#v, want empty", got)
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lyc-sk-") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "mkdir temp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func listenUnixSocket(t *testing.T, path string) net.Listener {
	t.Helper()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(path)
	})
	return ln
}
