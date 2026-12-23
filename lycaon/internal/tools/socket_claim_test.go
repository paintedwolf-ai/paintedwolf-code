//go:build linux || darwin

package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

type socketPermitChange struct {
	memorySocketRuntime
	after func()
}

func (r *socketPermitChange) ConsumePermit(identity hitl.EffectPermitIdentity, digest string, grant confine.SocketGrant) (bool, error) {
	ok, err := r.memorySocketRuntime.ConsumePermit(identity, digest, grant)
	if ok && r.after != nil {
		r.after()
		r.after = nil
	}
	return ok, err
}

func TestSocketClaimKeepsReviewedBindingAcrossPermitConsumption(t *testing.T) {
	for _, test := range []struct {
		name                           string
		changeAlias, replace, withdraw bool
	}{
		{name: "stable"},
		{name: "alias selects another authorized grant", changeAlias: true},
		{name: "different socket replaces reviewed path", replace: true},
		{name: "permit unavailable", withdraw: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := shortTempDir(t)
			path := filepath.Join(dir, "original")
			other := filepath.Join(dir, "alternative")
			alias := filepath.Join(dir, "link")
			first := listenUnixSocket(t, path)
			listenUnixSocket(t, other)
			testutil.FailErr(t, "create alias", os.Symlink(path, alias))
			ctx, scope := socketref.WithScope(t.Context())
			defer scope.Close()
			rt := &socketPermitChange{}
			recorder := &mediatedRecorder{}
			tc := ToolContext{
				Identity: InvocationIdentity{SessionID: "session", ToolCallID: "claim"},
				Socket:   InvocationSocket{SocketCapabilityRuntime: rt, SocketActionDigest: "digest"},
				Local:    InvocationLocal{AuthzRecorder: recorder},
			}
			for _, name := range []string{path, other} {
				g, err := confine.ResolveSocketRequest(name)
				testutil.FailErr(t, "resolve socket", err)
				g, err = confine.CaptureSocketGrant(ctx, g)
				testutil.FailErr(t, "capture socket", err)
				tc.Socket.SocketGrants = append(tc.Socket.SocketGrants, g)
				if !test.withdraw {
					rt.IssuePermit(tc.ChatSessionID(), tc.PermitIdentity(), tc.Socket.SocketActionDigest, g)
				}
			}
			if test.changeAlias {
				rt.after = func() {
					testutil.FailErr(t, "remove alias", os.Remove(alias))
					testutil.FailErr(t, "redirect alias", os.Symlink(other, alias))
				}
			}
			if test.replace {
				rt.after = func() {
					testutil.FailErr(t, "close original", first.Close())
					listenUnixSocket(t, path)
				}
			}
			selected, reject := ClaimDeclaredSocket(ctx, tc, alias)
			if test.withdraw || test.replace || test.changeAlias {
				want := policycode.SandboxSocketPathChanged
				if test.withdraw {
					want = policycode.SandboxSocketPermitRequired
				}
				if reject == nil || reject.Code != want || selected.Binding.ID != "" || len(recorder.applied) != 0 {
					t.Fatalf("claim %+v rejection %v applied %+v", selected, reject, recorder.applied)
				}
				return
			}
			if reject != nil || selected.Binding != tc.Socket.SocketGrants[0].Binding || len(recorder.applied) != 1 || len(recorder.applied[0].Sockets) != 1 || recorder.applied[0].Sockets[0].ApprovedPath != path {
				t.Fatalf("claim %+v rejection %v applied %+v", selected, reject, recorder.applied)
			}
		})
	}
}

func TestSocketScopeObservationsCannotAuthorizeAClaim(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "review")
	listenUnixSocket(t, path)
	ctx, owner := socketref.WithScope(t.Context())
	defer owner.Close()
	grant, err := confine.ResolveSocketRequest(path)
	testutil.FailErr(t, "resolve socket", err)
	grant, err = confine.CaptureSocketGrant(ctx, grant)
	testutil.FailErr(t, "capture socket", err)
	another, err := socketref.Capture(path)
	testutil.FailErr(t, "capture second reference", err)
	defer another.Close()
	distinct := grant
	distinct.Binding = another.Binding()
	recorder := &mediatedRecorder{}
	tc := ToolContext{
		Identity: InvocationIdentity{SessionID: "session", ToolCallID: "claim"},
		Local:    InvocationLocal{AuthzRecorder: recorder},
		Socket:   InvocationSocket{SocketGrants: []confine.SocketGrant{grant}, DurableSocketGrants: []confine.SocketGrant{distinct}, SocketCapabilityRuntime: &memorySocketRuntime{task: []confine.SocketGrant{distinct}}, SocketActionDigest: "digest"},
	}
	scopes, err := enumvalues.Of[confine.SocketScope]()
	testutil.FailErr(t, "declared socket scopes", err)
	for _, scope := range append(scopes, "", "unknown") {
		for _, key := range []string{"", "malformed", capabilitygrants.SocketGrantPairKey(grant)} {
			tc.Socket.SocketScopes = map[string]confine.SocketScope{key: scope}
			if claimed, reject := ClaimDeclaredSocket(ctx, tc, path); reject == nil || reject.Code != policycode.SandboxSocketPermitRequired || claimed.Binding.ID != "" || len(recorder.applied) != 0 {
				t.Fatalf("observed %q acquired authority: %+v %v", scope, claimed, reject)
			}
		}
	}
	tc.Socket.DurableSocketGrants = []confine.SocketGrant{grant}
	if claimed, reject := ClaimDeclaredSocket(ctx, tc, path); reject != nil || claimed.Binding != grant.Binding || len(recorder.applied) != 1 {
		t.Fatalf("exact binding failed: %+v %v", claimed, reject)
	}
}
