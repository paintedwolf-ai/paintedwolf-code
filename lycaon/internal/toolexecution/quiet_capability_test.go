package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// everyQuietLive holds a live quiet for every key.
type everyQuietLive struct{ hitl.ApprovalGate }

func (everyQuietLive) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, true
}

// A quiet stands for a socket set or direct network access only when the
// decision names that capability as a reason; a quieted unconfined run grants
// neither.
func TestQuietAnswersCapabilityCardsOnlyForTheirOwnReasons(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	executor.Approvals.approvalGate = everyQuietLive{}
	channel := string(api.GateUnobservedChannel) + ":"
	reasons := map[string]string{
		"unconfined": channel + "unconfined",
		"socket":     channel + gate.UnobservedSocketsPrefix + "digest",
		"direct":     channel + gate.EgressDirectIP,
	}
	socket := hitl.ApprovalTarget{Kind: "socket"}
	direct := hitl.ApprovalTarget{Kind: "direct_ip"}
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", ToolCallID: "call"}}
	for _, tc := range []struct {
		name    string
		reason  string
		targets []hitl.ApprovalTarget
		raise   toolApprovalRaise
		want    bool
	}{
		{name: "action", reason: "unconfined", want: true},
		{name: "socket under unconfined", reason: "unconfined", targets: []hitl.ApprovalTarget{socket}},
		{name: "socket under its reason", reason: "socket", targets: []hitl.ApprovalTarget{socket}, want: true},
		{name: "direct under unconfined", reason: "unconfined", targets: []hitl.ApprovalTarget{direct}},
		{name: "direct under its reason", reason: "direct", targets: []hitl.ApprovalTarget{direct}, want: true},
		{name: "both under one reason", reason: "direct", targets: []hitl.ApprovalTarget{socket, direct}},
		{name: "socket payload without plan", reason: "unconfined", raise: toolApprovalRaise{SocketCapability: &hitl.SocketCapability{}}},
		{name: "direct payload without plan", reason: "direct", raise: toolApprovalRaise{DirectIPCapability: &hitl.DirectIPCapability{}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.raise
			in.Action = action
			in.Decision = &gate.Decision{Primary: api.GateUnobservedChannel, ReasonKey: reasons[tc.reason]}
			if tc.targets != nil {
				in.Plan = &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{Targets: tc.targets}}
			}
			if got := executor.Approvals.decisionQuieted("chat", in); got != tc.want {
				t.Fatalf("quieted = %v, want %v", got, tc.want)
			}
		})
	}
}

// A quiet answer chose no option, so the socket card installs the once-permits
// for its sockets and any direct network access it carries.
func TestQuietSocketAnswerInstallsTheCardsPermits(t *testing.T) {
	sockets := &memorySocketRuntime{}
	direct := &memoryDirectIPRuntime{}
	executor := NewExecutor(nil, nil, "")
	executor.Capabilities.socketRuntime = sockets
	executor.Capabilities.directIPRuntime = direct
	tc := tools.ToolContext{}
	tc.Identity.SessionID, tc.Identity.ToolCallID = "sess", "call"
	grant := confine.SocketGrant{ApprovedPath: "/run/a.sock", ResolvedPath: "/run/a.sock"}
	review := &directIPApprovalReview{Lease: hitl.DirectIPLease{ActionDigest: "direct", RequestDigest: "req", ConfinementDigest: "conf"}}
	executor.Capabilities.issueQuietSocketPermits(tc, "action", []confine.SocketGrant{grant}, review)
	if got := sockets.AuthorizedGrants("chat", tc.PermitIdentity(), "action", []confine.SocketGrant{grant}); len(got) != 1 {
		t.Fatalf("socket permits = %+v, want the card's socket", got)
	}
	if !direct.Authorized(tc.PermitIdentity(), "direct") {
		t.Fatal("direct network permit missing after a quiet answer")
	}
}
