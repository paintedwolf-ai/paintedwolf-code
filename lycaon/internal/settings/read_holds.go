package settings

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ReadHolds returns the path rules that hold reads of the call action describes,
// or nil when none can. A file a rule covers is judged as if the call had named
// it, so saved approvals and the answer to this call's card count.
func (g *RuleApprovalGate) ReadHolds(ctx context.Context, action hitl.ProposedAction) *hitl.ReadHolds {
	if g == nil || g.store == nil {
		return nil
	}
	policy := g.policyFor(ctx, action)
	var held []ApprovalRule
	var folders []string
	var rules []PathRule
	for _, layer := range [][]ApprovalRule{policy.layers.Device, policy.layers.Project} {
		for _, rule := range layer {
			if rule.Category == ApprovalCategoryPath && (rule.Effect == ApprovalEffectDeny || rule.Effect == ApprovalEffectAsk && !policy.promptsDisabled) {
				held, rules = append(held, rule), append(rules, rule.pathRule(action.Scope.Folders))
				folders = append(folders, rule.Source.Folder)
			}
		}
	}
	if len(rules) == 0 {
		return nil
	}
	approvals := g.readApprovals(action)
	return &hitl.ReadHolds{
		Key: digestJSON(approvalRuleMatches(held, ""), folders, action.Scope.Folders, policy.config.Posture, approvals),
		Of: func(path string, places projectroot.FilePlaces) (hitl.ApprovalRuleMatch, bool) {
			covering := slices.IndexFunc(rules, func(rule PathRule) bool { _, covered := places.Find(rule.Covers); return covered })
			if covering < 0 {
				return hitl.ApprovalRuleMatch{}, false
			}
			// A list kept past the call must not follow approvals its key does not name.
			if g.readApprovals(action) != approvals {
				return approvalRuleMatches(held[covering:covering+1], "")[0], true
			}
			read := action
			read.Invocation.Files, read.Invocation.ResolvedFiles = []string{path}, []string{path}
			read.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: path}}
			read.Invocation.Places = []projectroot.FilePlaces{places}
			result := g.evaluate(ctx, read, policy)
			if !result.Denied && !result.Required() {
				return hitl.ApprovalRuleMatch{}, false
			}
			at := slices.IndexFunc(result.MatchedRules, func(rule hitl.ApprovalRuleMatch) bool { return rule.Category == string(ApprovalCategoryPath) })
			if at < 0 {
				return hitl.ApprovalRuleMatch{}, false
			}
			return result.MatchedRules[at], true
		},
	}
}

// readApprovals identifies the approvals that can open a covered file to action.
func (g *RuleApprovalGate) readApprovals(action hitl.ProposedAction) string {
	var reviewed []hitl.ShownFile
	if review := action.Invocation.CurrentActionReview; review != nil {
		reviewed = review.Shown.Files
	}
	return digestJSON(g.ListGrants(action.Scope.ChatSession()), reviewed, action.Invocation.ApprovedFileAccess)
}

func digestJSON(parts ...any) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		// Unidentified facts share no key.
		raw = []byte(err.Error())
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
