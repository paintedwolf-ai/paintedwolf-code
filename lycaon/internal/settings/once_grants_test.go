package settings

import (
	"errors"
	"net"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPutOnceSocketGrantIsAllOrNone(t *testing.T) {
	grants := newSessionGrants()
	defer grants.close()

	sockPath := filepath.Join(t.TempDir(), "first.sock")
	listener, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix socket", err)
	defer listener.Close()

	origLease, err := socketref.Capture(sockPath)
	testutil.FailErr(t, "capture first socket", err)
	binding := origLease.Binding()

	identity := hitl.EffectPermitIdentity{
		SessionID:   "sess-1",
		ToolCallID:  "call-1",
		ExecutionID: "exec-1",
	}
	actionDigest := "digest-abc"
	first := hitl.ApprovalSocketTarget{
		ApprovedPath: sockPath,
		ResolvedPath: sockPath,
		Binding:      binding,
	}
	second := hitl.ApprovalSocketTarget{
		ApprovedPath: filepath.Join(t.TempDir(), "broken-second.sock"),
		ResolvedPath: "", // invalid target causes second socket preparation to fail
		Binding:      socketref.Binding{},
	}

	grant := hitl.ApprovalGrant{
		ID:            "grant-multi",
		ChatSessionID: "root-sess",
		Scope:         hitl.ApprovalGrantScopeOnce,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategorySocketPath,
			Socket:   &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{first, second}},
		},
		Permit: &hitl.PermitBinding{
			Identity:     identity,
			ActionDigest: actionDigest,
		},
	}

	created, err := grants.putOnce(grant)
	if err == nil || created {
		t.Fatalf("putOnce(valid+invalid) = (%v, %v), want error and false", created, err)
	}

	firstKey, err := hitl.SocketOncePermitKey(identity, actionDigest, confine.SocketGrant{
		ApprovedPath: first.ApprovedPath,
		ResolvedPath: first.ResolvedPath,
		Binding:      first.Binding,
	})
	testutil.FailErr(t, "SocketOncePermitKey", err)
	if grants.hasOnce(firstKey.String()) {
		t.Fatalf("first socket permit %q remained stored after second socket failed", firstKey.String())
	}

	// Releasing the caller's original lease must leave zero owners; any leaked
	// lease held by putOnce would keep binding.Acquire succeeding.
	origLease.Close()
	if leaked, err := binding.Acquire(); !errors.Is(err, socketref.ErrUnbound) {
		if leaked != nil {
			leaked.Close()
		}
		t.Fatalf("binding.Acquire() after closing caller lease = (%v, %v), want ErrUnbound (putOnce leaked first socket lease)", leaked, err)
	}
}
