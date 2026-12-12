package approvalstate

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
)

func TestNativeChildOncePermitNeverCoversSiblingOrStructuredCall(t *testing.T) {
	first := hitl.EffectPermitIdentity{SessionID: "session", ToolCallID: "actual-model-call", ExecutionID: "first-child"}
	sibling := first
	sibling.ExecutionID = "second-child"
	legacy := first
	legacy.ExecutionID = ""
	sockets := NewSocketCapabilityRuntime()
	grant := confine.SocketGrant{ApprovedPath: "/fixture/service.sock", ResolvedPath: "/fixture/service.sock", Binding: socketref.Binding{Enforcement: socketref.KernelPathname}}
	sockets.IssuePermit((first).SessionID, first, "same-semantic-action", grant)
	direct := NewDirectIPCapabilityRuntime()
	direct.IssuePermit(first, "same-semantic-action", "request", "confinement")
	for _, other := range []hitl.EffectPermitIdentity{sibling, legacy} {
		if ok, _ := sockets.ConsumePermit(other, "same-semantic-action", grant); ok {
			t.Fatal("socket once permit crossed child identity")
		}
		if direct.Authorized(other, "same-semantic-action") {
			t.Fatal("direct once permit crossed child identity")
		}
	}
	if ok, err := sockets.ConsumePermit(first, "same-semantic-action", grant); err != nil || !ok {
		t.Fatalf("actual socket child lost permit: %v", err)
	}
	if ok, err := direct.ConsumePermit(first, "same-semantic-action", "request", "confinement"); err != nil || !ok {
		t.Fatalf("actual direct child lost permit: %v", err)
	}
	sockets.IssuePermit((legacy).SessionID, legacy, "same-semantic-action", grant)
	direct.IssuePermit(legacy, "same-semantic-action", "request", "confinement")
	if ok, _ := sockets.ConsumePermit(first, "same-semantic-action", grant); ok || direct.Authorized(first, "same-semantic-action") {
		t.Fatal("retained structured authority granted native child")
	}
	if ok, _ := sockets.ConsumePermit(legacy, "same-semantic-action", grant); !ok || !direct.Authorized(legacy, "same-semantic-action") {
		t.Fatal("native correlation broke retained structured authority")
	}
}

// TestOnceGrantPermitBindingProperty is a seeded randomized property test
// verifying that a once grant (direct_ip, socket, control_plane) is consumed
// by exactly one action whose identifiers match; a second use, any mutated
// identifier or digest, or use after ReleaseRun / ForgetSession is refused.
//
//nolint:funlen // One randomized property over single-use permit binding.
func TestOnceGrantPermitBindingProperty(t *testing.T) {
	const trials = 50
	seed := uint64(time.Now().UnixNano())
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	randToken := func(prefix string) string {
		return fmt.Sprintf("%s-%016x", prefix, rng.Uint64())
	}
	mutateToken := func(orig string) string {
		for {
			candidate := fmt.Sprintf("mut-%016x", rng.Uint64())
			if candidate != orig {
				return candidate
			}
		}
	}

	t.Run("direct_ip", func(t *testing.T) {
		for trial := range trials {
			id := hitl.EffectPermitIdentity{
				SessionID:   randToken("sess"),
				ToolCallID:  randToken("call"),
				ExecutionID: randToken("exec"),
			}
			actionDigest := randToken("act")
			reqDigest := randToken("req")
			confDigest := randToken("conf")

			rt := NewDirectIPCapabilityRuntime()
			rt.IssuePermit(id, actionDigest, reqDigest, confDigest)

			// Mutating any field of EffectPermitIdentity must not consume.
			badIDs := []hitl.EffectPermitIdentity{
				{SessionID: mutateToken(id.SessionID), ToolCallID: id.ToolCallID, ExecutionID: id.ExecutionID},
				{SessionID: id.SessionID, ToolCallID: mutateToken(id.ToolCallID), ExecutionID: id.ExecutionID},
				{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: mutateToken(id.ExecutionID)},
				{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: ""},
			}
			for _, badID := range badIDs {
				if ok, _ := rt.ConsumePermit(badID, actionDigest, reqDigest, confDigest); ok {
					t.Fatalf("seed=%d trial=%d: consumed direct_ip permit with mutated identity %+v (want %+v)", seed, trial, badID, id)
				}
			}
			// Mutated action digest must not consume.
			if ok, _ := rt.ConsumePermit(id, mutateToken(actionDigest), reqDigest, confDigest); ok {
				t.Fatalf("seed=%d trial=%d: consumed direct_ip permit with mutated actionDigest", seed, trial)
			}
			// Exact 4 identifiers succeed once.
			if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); err != nil || !ok {
				t.Fatalf("seed=%d trial=%d: exact direct_ip permit failed: ok=%v err=%v", seed, trial, ok, err)
			}
			// Second consumption must be refused.
			if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); err != nil || ok {
				t.Fatalf("seed=%d trial=%d: second direct_ip consumption succeeded: ok=%v err=%v", seed, trial, ok, err)
			}

			// Mutated request digest is refused and burns the permit.
			rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
			if ok, err := rt.ConsumePermit(id, actionDigest, mutateToken(reqDigest), confDigest); err == nil || ok {
				t.Fatalf("seed=%d trial=%d: mutated requestDigest allowed: ok=%v err=%v", seed, trial, ok, err)
			}
			if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
				t.Fatalf("seed=%d trial=%d: direct_ip permit survived mutated requestDigest", seed, trial)
			}

			// Mutated confinement digest is refused and burns the permit.
			rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
			if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, mutateToken(confDigest)); err == nil || ok {
				t.Fatalf("seed=%d trial=%d: mutated confinementDigest allowed: ok=%v err=%v", seed, trial, ok, err)
			}

			// ReleaseRun and ForgetSession refuse subsequent consumption.
			rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
			rt.ReleaseRun(id.SessionID)
			if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
				t.Fatalf("seed=%d trial=%d: direct_ip permit survived ReleaseRun", seed, trial)
			}
			rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
			rt.ForgetSession(id.SessionID)
			if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
				t.Fatalf("seed=%d trial=%d: direct_ip permit survived ForgetSession", seed, trial)
			}
		}
	})

	t.Run("socket", func(t *testing.T) {
		for trial := range trials {
			rootSession := randToken("root")
			id := hitl.EffectPermitIdentity{
				SessionID:   randToken("sess"),
				ToolCallID:  randToken("call"),
				ExecutionID: randToken("exec"),
			}
			actionDigest := randToken("act")
			sockPath := fmt.Sprintf("/fixture/%s.sock", randToken("svc"))
			g := confine.SocketGrant{
				ApprovedPath: sockPath,
				ResolvedPath: sockPath,
				Binding:      socketref.Binding{Enforcement: socketref.KernelPathname},
			}

			rt := NewSocketCapabilityRuntime()
			rt.IssuePermit(rootSession, id, actionDigest, g)

			// Mutated identity fields must not consume.
			badIDs := []hitl.EffectPermitIdentity{
				{SessionID: mutateToken(id.SessionID), ToolCallID: id.ToolCallID, ExecutionID: id.ExecutionID},
				{SessionID: id.SessionID, ToolCallID: mutateToken(id.ToolCallID), ExecutionID: id.ExecutionID},
				{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: mutateToken(id.ExecutionID)},
				{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: ""},
			}
			for _, badID := range badIDs {
				if ok, _ := rt.ConsumePermit(badID, actionDigest, g); ok {
					t.Fatalf("seed=%d trial=%d: consumed socket permit with mutated identity %+v", seed, trial, badID)
				}
			}
			// Mutated action digest or target path must not consume.
			if ok, _ := rt.ConsumePermit(id, mutateToken(actionDigest), g); ok {
				t.Fatalf("seed=%d trial=%d: socket permit matched mutated actionDigest", seed, trial)
			}
			otherTarget := g
			otherPath := fmt.Sprintf("/fixture/%s.sock", mutateToken("svc"))
			otherTarget.ApprovedPath = otherPath
			otherTarget.ResolvedPath = otherPath
			if ok, _ := rt.ConsumePermit(id, actionDigest, otherTarget); ok {
				t.Fatalf("seed=%d trial=%d: socket permit matched mutated target path", seed, trial)
			}

			// Exact match succeeds once, second use fails.
			if ok, err := rt.ConsumePermit(id, actionDigest, g); err != nil || !ok {
				t.Fatalf("seed=%d trial=%d: exact socket permit failed: ok=%v err=%v", seed, trial, ok, err)
			}
			if ok, err := rt.ConsumePermit(id, actionDigest, g); err != nil || ok {
				t.Fatalf("seed=%d trial=%d: second socket consumption succeeded: ok=%v err=%v", seed, trial, ok, err)
			}

			// ReleaseRun and ForgetSession refuse subsequent consumption.
			rt.IssuePermit(rootSession, id, actionDigest, g)
			rt.ReleaseRun(rootSession)
			if ok, _ := rt.ConsumePermit(id, actionDigest, g); ok {
				t.Fatalf("seed=%d trial=%d: socket permit survived ReleaseRun", seed, trial)
			}
			rt.IssuePermit(rootSession, id, actionDigest, g)
			rt.ForgetSession(rootSession)
			if ok, _ := rt.ConsumePermit(id, actionDigest, g); ok {
				t.Fatalf("seed=%d trial=%d: socket permit survived ForgetSession", seed, trial)
			}
		}
	})

	t.Run("control_plane", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("LYCAON_CONFIG_DIR", stateDir)
		target := filepath.Join(stateDir, "authority")
		if err := os.WriteFile(target, []byte("control-plane-fixture"), 0o600); err != nil {
			t.Fatalf("seed control-plane target: %v", err)
		}
		readBinding, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
		if err != nil {
			t.Fatalf("capture read binding: %v", err)
		}
		writeBinding, err := confine.CaptureControlPlaneAccess(target, confine.AccessWrite, confine.ControlPlaneAccessScope{})
		if err != nil {
			t.Fatalf("capture write binding: %v", err)
		}

		for trial := range trials {
			identity := confine.ControlPlaneInvocation{
				ProjectID:   randToken("proj"),
				SessionID:   randToken("sess"),
				ToolCallID:  randToken("call"),
				ExecutionID: randToken("exec"),
				NativeRead:  true,
			}
			actionDigest := randToken("act")
			checkpoint := randToken("cp")

			rt := NewSandboxPathGrantRuntime()
			created, err := rt.InstallControlPlaneAccess(identity, readBinding, actionDigest, checkpoint)
			if err != nil || !created {
				t.Fatalf("seed=%d trial=%d: install control_plane permit: created=%v err=%v", seed, trial, created, err)
			}

			// Mutated identity fields, actionDigest, or access mode must not match.
			badIdents := []confine.ControlPlaneInvocation{
				{ProjectID: mutateToken(identity.ProjectID), SessionID: identity.SessionID, ToolCallID: identity.ToolCallID, ExecutionID: identity.ExecutionID, NativeRead: true},
				{ProjectID: identity.ProjectID, SessionID: mutateToken(identity.SessionID), ToolCallID: identity.ToolCallID, ExecutionID: identity.ExecutionID, NativeRead: true},
				{ProjectID: identity.ProjectID, SessionID: identity.SessionID, ToolCallID: mutateToken(identity.ToolCallID), ExecutionID: identity.ExecutionID, NativeRead: true},
				{ProjectID: identity.ProjectID, SessionID: identity.SessionID, ToolCallID: identity.ToolCallID, ExecutionID: mutateToken(identity.ExecutionID), NativeRead: true},
				{ProjectID: identity.ProjectID, SessionID: identity.SessionID, ToolCallID: identity.ToolCallID, ExecutionID: identity.ExecutionID, NativeRead: false},
			}
			for _, bad := range badIdents {
				if p := rt.ControlPlaneAccess(bad, readBinding, actionDigest); p != nil {
					t.Fatalf("seed=%d trial=%d: control_plane permit matched mutated identity %+v", seed, trial, bad)
				}
			}
			if p := rt.ControlPlaneAccess(identity, readBinding, mutateToken(actionDigest)); p != nil {
				t.Fatalf("seed=%d trial=%d: control_plane permit matched mutated actionDigest", seed, trial)
			}
			if p := rt.ControlPlaneAccess(identity, writeBinding, actionDigest); p != nil {
				t.Fatalf("seed=%d trial=%d: control_plane read permit matched write binding", seed, trial)
			}

			// Exact match succeeds once via OpenNativeRead; second use is refused.
			permit := rt.ControlPlaneAccess(identity, readBinding, actionDigest)
			if permit == nil {
				t.Fatalf("seed=%d trial=%d: exact control_plane permit missing", seed, trial)
			}
			f, err := permit.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{})
			if err != nil {
				t.Fatalf("seed=%d trial=%d: first OpenNativeRead failed: %v", seed, trial, err)
			}
			_ = f.Close()
			if f2, err := permit.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{}); err == nil {
				_ = f2.Close()
				t.Fatalf("seed=%d trial=%d: second OpenNativeRead succeeded on one-use permit", seed, trial)
			}

			// ReleaseRun revokes both lookup and any held permit handle.
			rtRelease := NewSandboxPathGrantRuntime()
			if created, err := rtRelease.InstallControlPlaneAccess(identity, readBinding, actionDigest, checkpoint); err != nil || !created {
				t.Fatalf("seed=%d trial=%d: reinstall for ReleaseRun: %v", seed, trial, err)
			}
			held := rtRelease.ControlPlaneAccess(identity, readBinding, actionDigest)
			rtRelease.ReleaseRun(identity.SessionID)
			if rtRelease.ControlPlaneAccess(identity, readBinding, actionDigest) != nil {
				t.Fatalf("seed=%d trial=%d: control_plane permit survived ReleaseRun", seed, trial)
			}
			if f, err := held.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{}); err == nil {
				_ = f.Close()
				t.Fatalf("seed=%d trial=%d: held control_plane permit opened after ReleaseRun", seed, trial)
			}

			// ForgetSession revokes both lookup and any held permit handle.
			rtForget := NewSandboxPathGrantRuntime()
			if created, err := rtForget.InstallControlPlaneAccess(identity, readBinding, actionDigest, checkpoint); err != nil || !created {
				t.Fatalf("seed=%d trial=%d: reinstall for ForgetSession: %v", seed, trial, err)
			}
			held = rtForget.ControlPlaneAccess(identity, readBinding, actionDigest)
			rtForget.ForgetSession(identity.SessionID)
			if rtForget.ControlPlaneAccess(identity, readBinding, actionDigest) != nil {
				t.Fatalf("seed=%d trial=%d: control_plane permit survived ForgetSession", seed, trial)
			}
			if f, err := held.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{}); err == nil {
				_ = f.Close()
				t.Fatalf("seed=%d trial=%d: held control_plane permit opened after ForgetSession", seed, trial)
			}
		}
	})
}
