package toolexecution

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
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
	// directory is where the program starts.
	directory string
	// reached holds the approvals of stages asked about when reached, by
	// their exact action.
	reached map[string][]*hitl.ApprovalResult
	// rules holds, by program, the rules an answer covers for its further
	// stages.
	rules map[string][]hitl.ApprovalRuleMatch
}

// toolPolicyApproval is one tool-policy reason of the pre-run card. Empty
// words name the invocation itself; a stage also has the directory its text
// has it run in.
type toolPolicyApproval struct {
	words     string
	directory string
	approval  *hitl.ApprovalResult
}

// toolPolicyCapture receives the approval a pre-run stage would ask for.
type toolPolicyCapture struct {
	// command is the command line the stage belongs to.
	command  string
	approval *hitl.ApprovalResult
	// change is what a stage that changes files will ask at its change.
	change *hitl.ApprovalResult
}

// answersChanges reports whether one answer about the whole command, asked for
// by the person's own rules alone, spares the questions of several changes.
func answersChanges(whole *hitl.ApprovalResult, changes []*hitl.ApprovalResult) bool {
	if whole == nil || whole.Decision == nil || slices.ContainsFunc(whole.Decision.Gates(), func(gate api.ApprovalGate) bool { return gate != api.GateUserRule }) {
		return false
	}
	spared := 0
	for _, change := range changes {
		if len(change.MatchedRules) > 0 && !slices.ContainsFunc(change.MatchedRules, func(match hitl.ApprovalRuleMatch) bool {
			return !slices.ContainsFunc(whole.MatchedRules, match.SameRule)
		}) {
			spared++
		}
	}
	return spared > 1
}

// StartProgramIn records the directory the program of this call starts in, to
// which the stages its card showed are relative.
func StartProgramIn(ctx context.Context, directory string) {
	call, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
	if call = call.outermost(); call == nil {
		return
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	call.directory = cmp.Or(call.directory, directory)
}

func (c *callApprovals) outermost() *callApprovals {
	for c != nil && c.outer != nil {
		c = c.outer
	}
	return c
}

// withCallApprovals returns the record of this invocation, opening one inside
// the record of the call that reached it.
func withCallApprovals(ctx context.Context, tc tools.ToolContext) (context.Context, *callApprovals) {
	outer, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
	if outer != nil && outer.action == tc.EffectActionID() {
		return ctx, outer
	}
	record := &callApprovals{action: tc.EffectActionID(), outer: outer, reached: map[string][]*hitl.ApprovalResult{}, rules: map[string][]hitl.ApprovalRuleMatch{}}
	return context.WithValue(ctx, callApprovalsKey{}, record), record
}

// addCard records the answered pre-run card.
func (c *callApprovals) addCard(final *hitl.CheckpointResponse, approvals []toolPolicyApproval) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.final, c.card = final, append(c.card, approvals...)
}

// addReached records a stage a person approved once it was reached, so that
// neither the same action nor, where the card offered it, the same rule about
// the program's further stages asks again in this call.
func (c *callApprovals) addReached(action string, approval *hitl.ApprovalResult) {
	if c = c.outermost(); c == nil || action == "" || approval == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reached[action] = append(c.reached[action], approval)
	if program := approval.FurtherStages; program != "" {
		c.rules[program] = append(c.rules[program], approval.MatchedRules...)
	}
}

// coversFurther reports whether an earlier answer in this call covers a stage
// that only the same rules ask about.
func (c *callApprovals) coversFurther(approval *hitl.ApprovalResult) bool {
	if c = c.outermost(); c == nil || approval == nil || approval.FurtherStages == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !slices.ContainsFunc(approval.MatchedRules, func(match hitl.ApprovalRuleMatch) bool {
		return !slices.ContainsFunc(c.rules[approval.FurtherStages], match.SameRule)
	})
}

// furtherStages names the program of a reached stage whose card can cover the
// program's further stages too: only the person's own rules ask about it, and it
// neither stops a program nor changes files. Those are reviewed one by one.
func (c *callApprovals) furtherStages(tc tools.ToolContext, args map[string]any, approval *hitl.ApprovalResult) string {
	if c == nil || c.action == tc.EffectActionID() || approval == nil || approval.Decision == nil || len(approval.MatchedRules) == 0 ||
		len(tc.Invocation.NativeStages) != 1 || len(tc.Invocation.NativeStages[0].Argv) == 0 ||
		len(approval.FileAccess) > 0 || approval.HostResourceApproval || len(approval.Detections) > 0 ||
		tc.Invocation.Contract.Supports(toolcontract.CapabilityFileChange) || tc.Invocation.Contract.LandsWorkerFiles ||
		slices.ContainsFunc(approval.Shown.Files, func(file hitl.ShownFile) bool { return file.Change != hitl.FileRead }) {
		return ""
	}
	if _, stops := commandprogram.StopTargetLines(args); stops {
		return ""
	}
	for _, gate := range approval.Decision.Gates() {
		if gate != api.GateUserRule {
			return ""
		}
	}
	return tc.Invocation.NativeStages[0].Argv[0]
}

// covering returns the approvals the cards gave for this invocation, and the
// answer to the pre-run card among them.
func (c *callApprovals) covering(tc tools.ToolContext, action string) ([]*hitl.ApprovalResult, *hitl.CheckpointResponse) {
	words, directory := "", ""
	if len(tc.Invocation.NativeStages) == 1 {
		words = stageWords(tc.Invocation.NativeStages[0].Argv)
	}
	if op := tc.Invocation.NativeOperation; op != nil {
		directory = op.Invocation().Scope.Directory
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
				approval.FileAccess = sharedAccess(item.approval.FileAccess, tc.Invocation.NativeOperation)
			case item.words != words || !c.runsIn(item.directory, directory):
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

// runsIn reports whether a stage was reached in the directory its text gives.
// A program whose start is unknown decides nothing.
func (c *callApprovals) runsIn(written, reached string) bool {
	if !filepath.IsAbs(written) {
		if c.directory == "" {
			return false
		}
		written = filepath.Join(c.directory, written)
	}
	return written == reached
}

// redirectApprovals returns the card's approvals as they hold for a file that a
// redirect or a sourced script opens. The command's own part showed the files its
// text redirects; a stage's part showed files for that stage, which also answers
// for reading the same file where the opening sends nothing, or where only a rule
// about a tool asked and not one about the file.
func (c *callApprovals) redirectApprovals(onlyReads bool) []*hitl.ApprovalResult {
	var out []*hitl.ApprovalResult
	for ; c != nil; c = c.outer {
		c.mu.Lock()
		for _, item := range c.card {
			if item.approval == nil {
				continue
			}
			approval := *item.approval
			approval.FileAccess = nil
			if item.words != "" {
				// Nothing asked about the file, so it is enough that the card named it.
				anyUse := onlyToolRules(item.approval)
				approval.Shown.Files = slices.DeleteFunc(slices.Clone(approval.Shown.Files), func(file hitl.ShownFile) bool {
					switch file.Change {
					case hitl.FileRead:
						return !onlyReads && !anyUse
					case hitl.FileNamed:
						return !anyUse
					default:
						return true
					}
				})
			}
			out = append(out, &approval)
		}
		c.mu.Unlock()
	}
	return out
}

// onlyToolRules reports whether nothing but rules about a tool asked.
func onlyToolRules(approval *hitl.ApprovalResult) bool {
	return approval.Decision != nil && len(approval.MatchedRules) > 0 &&
		!slices.ContainsFunc(approval.Decision.Gates(), func(gate api.ApprovalGate) bool { return gate != api.GateUserRule }) &&
		!slices.ContainsFunc(approval.MatchedRules, func(match hitl.ApprovalRuleMatch) bool {
			return match.Category != string(hitl.ApprovalGrantCategoryTool)
		})
}

// wholeCallApprovals are what a person answered about the whole command, as it
// stands for a change or a record write one of its stages makes. What asks
// about the change or the write itself is not in it.
func (c *callApprovals) wholeCallApprovals() []*hitl.ApprovalResult {
	if c = c.outermost(); c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*hitl.ApprovalResult
	for _, item := range c.card {
		if item.words == "" && item.approval != nil && item.approval.Decision != nil {
			out = append(out, wholeCallReasons(item.approval))
		}
	}
	return out
}

// wholeCallReasons is a command's approval as its stages share it: the rules
// that ask about the command. A detection names what one stage does, and a file
// is shown for the stage that names it.
func wholeCallReasons(approval *hitl.ApprovalResult) *hitl.ApprovalResult {
	shared := *approval
	shared.Detections = nil
	shared.Shown.Files = nil
	shared.WholeCommand = true
	return &shared
}

// sharedAccess is the part of a command's file access that one of its stages
// takes over. A stage that only reads gets no more than reading, and one that
// may send what it reads gets it through the program's reads.
func sharedAccess(access []pathgrant.Path, op *toolcontract.BoundOperation) []pathgrant.Path {
	if op == nil || op.ReadUse().MaySend {
		return nil
	}
	if !op.OnlyReads() {
		return access
	}
	return slices.DeleteFunc(slices.Clone(access), func(path pathgrant.Path) bool { return path.Access != pathgrant.AccessRead })
}

func stageWords(argv []string) string { return "argv\x00" + strings.Join(argv, "\x00") }
