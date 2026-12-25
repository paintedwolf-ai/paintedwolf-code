package sqlschema

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var openResultRules = []invariants.Invariant{
	{Name: "open-results-are-queried-as-a-group", Anchors: []invariants.Anchor{invariants.File(invariants.SchemaPath)}, Check: openResultsAreQueriedAsAGroup},
}

var (
	oneStateRegion = regexp.MustCompile(`--\s*codegen:WorkerMergeStatus=(\w+):start`)
	// A comparison of merge_status with one value, also inside COALESCE or NULLIF.
	mergeStatusCompared = regexp.MustCompile(`(?i)\bmerge_status\b(?:\s*,\s*'[^']*'\s*\))*\s*(?:==?|!=|<>|\bIS\s+NOT\b|\bIS\b|\b(?:NOT\s+)?IN\s*\()\s*('[^']*'|\?\d*|sqlc\.n?arg\(\s*\w+\s*\)|[:@$]\w+)`)
	mergeStatusCase     = regexp.MustCompile(`(?is)\bCASE\s+(?:\w+\.)?merge_status\s+WHEN\b`)
	clauseKeyword       = regexp.MustCompile(`(?i)\b(?:SET|WHERE|SELECT|FROM|ON|WHEN|HAVING)\b`)
	qualifier           = regexp.MustCompile(`\w+\.$`)
)

// A statement that asks whether a result waits to land lists the vocabulary's
// group. One state leaves out the results that wait for another reason, and a
// bound value hides which state is asked for. SET writes a state and asks nothing.
func openResultsAreQueriedAsAGroup(r *invariants.Run) {
	open := invariants.Unclaimed(r)
	eachStatement(r, func(source, sql string) {
		for _, m := range oneStateRegion.FindAllStringSubmatch(sql, -1) {
			if open[m[1]] {
				r.Report("%s generates a list of the open state %q alone; use a group of WorkerMergeStatus", source, m[1])
			}
		}
		text := stripSQLLineComments(codegenRegion.ReplaceAllString(sql, ""))
		if mergeStatusCase.MatchString(text) {
			r.Report("%s parts results by merge_status with CASE; ask for a group of WorkerMergeStatus", source)
		}
		for _, m := range mergeStatusCompared.FindAllStringSubmatchIndex(text, -1) {
			value := text[m[2]:m[3]]
			literal := strings.HasPrefix(value, "'")
			if literal && !open[strings.Trim(value, "'")] || assigned(text[:m[0]]) {
				continue
			}
			r.Report("%s compares merge_status with %s alone; list a group of WorkerMergeStatus in a codegen region", source, value)
		}
	})
}

// assigned reports a column that follows before in the list of a SET clause.
func assigned(before string) bool {
	before = strings.TrimSpace(qualifier.ReplaceAllString(before, ""))
	words := clauseKeyword.FindAllString(before, -1)
	return len(words) > 0 && strings.EqualFold(words[len(words)-1], "SET") &&
		(strings.HasSuffix(before, ",") || strings.EqualFold(before[max(0, len(before)-3):], "SET"))
}
