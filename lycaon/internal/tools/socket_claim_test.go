//go:build linux || darwin

package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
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
