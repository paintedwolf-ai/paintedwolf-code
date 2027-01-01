package feedback

import "strings"

// HumanApprovalLeaf is the review-bar gate. Approve satisfies it.
const HumanApprovalLeaf = "human_approval"

const evidencePassedPrefix = "evidence_passed:"

// ActionableFailedLeaves is the failed-leaf set for the gate banner under a tool
// result. A leaf that only the person or a review settles is left out.
func ActionableFailedLeaves(leaves []string) []string {
	out := make([]string, 0, len(leaves))
	for _, leaf := range leaves {
		leaf = strings.TrimSpace(leaf)
		if leaf == "" || leaf == HumanApprovalLeaf || strings.HasPrefix(leaf, evidencePassedPrefix) {
			continue
		}
		out = append(out, leaf)
	}
	return out
}
