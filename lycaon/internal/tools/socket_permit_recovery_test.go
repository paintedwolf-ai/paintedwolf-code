package tools

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

type failingPermitRuntime struct{ memorySocketRuntime }

func (*failingPermitRuntime) ConsumePermit(hitl.EffectPermitIdentity, string, confine.SocketGrant) (bool, error) {
	return false, errors.New("permit store unavailable")
}

func TestSocketPermitRecoveryDoesNotClaimBindingChanged(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "service.sock")
	_ = listenUnixSocket(t, path)
	grant, err := confine.ResolveSocketRequest(path)
	testutil.FailErr(t, "resolve socket", err)
	ctx, scope := socketref.WithScope(t.Context())
	defer scope.Close()
	grant, err = confine.CaptureSocketGrant(ctx, grant)
	testutil.FailErr(t, "capture socket", err)
	for _, runtime := range []SocketCapabilityRuntime{nil, &memorySocketRuntime{}, &failingPermitRuntime{}} {
		tc := ToolContext{Socket: InvocationSocket{SocketGrants: []confine.SocketGrant{grant}, SocketCapabilityRuntime: runtime}}
		_, reject := FinalizeSocketGrantsForSpawn(ctx, tc)
		if reject == nil || reject.Code != policycode.SandboxSocketPermitRequired {
			t.Fatalf("permit rejection = %+v", reject)
		}
	}
	_, reject := ClaimDeclaredSocket(ctx, ToolContext{}, path)
	if reject == nil || reject.Code != policycode.SandboxSocketPermitRequired {
		t.Fatalf("undeclared socket rejection = %+v", reject)
	}
}

func TestNativeClaimPreservesPermitForPathnameGrant(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "service.sock")
	_ = listenUnixSocket(t, path)
	grant, err := confine.ResolveSocketRequest(path)
	testutil.FailErr(t, "resolve socket", err)
	grant.Binding = socketref.Binding{Enforcement: socketref.KernelPathname}
	rt := &memorySocketRuntime{}
	tc := ToolContext{
		Identity: InvocationIdentity{SessionID: "session", ToolCallID: "claim"},
		Socket:   InvocationSocket{SocketGrants: []confine.SocketGrant{grant}, SocketCapabilityRuntime: rt, SocketActionDigest: "reviewed"},
	}
	rt.IssuePermit(tc.ChatSessionID(), tc.PermitIdentity(), tc.Socket.SocketActionDigest, grant)
	_, reject := ClaimDeclaredSocket(t.Context(), tc, path)
	if reject == nil || reject.Code != policycode.SandboxSocketPathChanged || reject.Data["state"] != "retained_reference_required" {
		t.Fatalf("native claim returned %+v", reject)
	}
	available, err := rt.ConsumePermit(tc.PermitIdentity(), tc.Socket.SocketActionDigest, grant)
	testutil.FailErr(t, "consume preserved permit", err)
	if !available {
		t.Fatal("refused native claim consumed the pathname permit")
	}
}
