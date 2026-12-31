package toolexecution

import (
	"cmp"
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
)

type callApprovalsKey struct{}

// callApprovals records what the cards of one invocation showed. A stage a
// program reaches is covered by the reasons a card gave for that stage, and by
// those it gave for the whole command; any other reason asks when reached.
type callApprovals struct {
	action string
	outer  *callApprovals

	mu sync.Mutex
	// card is the pre-run card's reasons, and final its answer.
	card  []toolPolicyApproval
	final *hitl.CheckpointResponse
	// reached holds the approvals of stages asked about when reached, by
	// their exact action.
	reached map[string][]*hitl.ApprovalResult
}

// toolPolicyApproval is one tool-policy reason of the pre-run card. Empty
// words name the invocation itself.
type toolPolicyApproval struct {
	words    string
	approval *hitl.ApprovalResult
}

// withCallApprovals returns the record of this invocation, opening one inside
// the record of the call that reached it.
func withCallApprovals(ctx context.Context, tc tools.ToolContext) (context.Context, *callApprovals) {
	outer, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
	if outer != nil && outer.action == tc.EffectActionID() {
		return ctx, outer
	}
	record := &callApprovals{action: tc.EffectActionID(), outer: outer, reached: map[string][]*hitl.ApprovalResult{}}
	return context.WithValue(ctx, callApprovalsKey{}, record), record
}

// addCard records the answered pre-run card.
func (c *callApprovals) addCard(final *hitl.CheckpointResponse, approvals []toolPolicyApproval) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.final, c.card = final, append(c.card, approvals...)
}

// addReached records a stage a person approved once it was reached, so that
// the same action does not ask again in this call.
func (c *callApprovals) addReached(action string, approval *hitl.ApprovalResult) {
	if c == nil || action == "" || approval == nil {
		return
	}
	for c.outer != nil {
		c = c.outer
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reached[action] = append(c.reached[action], approval)
}

// covering returns the approvals the cards gave for this invocation, and the
// answer to the pre-run card among them.
func (c *callApprovals) covering(tc tools.ToolContext, action string) ([]*hitl.ApprovalResult, *hitl.CheckpointResponse) {
	words := ""
	if len(tc.Invocation.NativeStages) == 1 {
		words = stageWords(tc.Invocation.NativeStages[0].Argv)
	}
	var out []*hitl.ApprovalResult
	var final *hitl.CheckpointResponse
	for ; c != nil; c = c.outer {
		c.mu.Lock()
		for _, item := range c.card {
			approval := item.approval
			switch {
			case approval == nil:
				continue
			case c.action == tc.EffectActionID():
			case c.outer != nil:
				continue
			case item.words == "":
				approval = wholeCallReasons(approval)
			case item.words != words:
				continue
			}
			out, final = append(out, approval), cmp.Or(final, c.final)
		}
		if c.outer == nil && action != "" {
			out = append(out, c.reached[action]...)
		}
		c.mu.Unlock()
	}
	return out, final
}

// wholeCallReasons is a command's approval as its stages share it: the rules
// that ask about the command. A detection names what one stage does.
func wholeCallReasons(approval *hitl.ApprovalResult) *hitl.ApprovalResult {
	shared := *approval
	shared.DetectionCitation = nil
	return &shared
}

func stageWords(argv []string) string { return "argv\x00" + strings.Join(argv, "\x00") }
