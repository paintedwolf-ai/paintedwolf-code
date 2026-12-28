package enumclosure

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	privateGitDir      = "internal/layeredfs/privategit"
	gitCommandDir      = "internal/tools/native/gitcmd"
	objectsNotKeptCode = "GIT_OBJECTS_NOT_KEPT"
)

// Every reason why a worker's objects were not kept has the fact that states it, and the policy has
// words for that fact. A reason without them reads as "not known".
var objectsNotKeptRule = invariants.Invariant{
	Name:  "every-cause-of-objects-not-kept-is-told",
	Claim: "Every cause of objects not kept is told.",
	Anchors: []invariants.Anchor{
		invariants.Decl(privateGitDir, "KeepCause"),
		invariants.Decl(privateGitDir, "EntryKind"),
		invariants.Decl(gitCommandDir, "Prepared.keepFacts"),
	},
	Check: everyCauseOfObjectsNotKeptIsTold,
}

func everyCauseOfObjectsNotKeptIsTold(r *invariants.Run) {
	policy, ok := invariants.HintConfig(r.Corpus).HintCodes[objectsNotKeptCode]
	if !ok {
		r.Fatalf("%s is not a policy", objectsNotKeptCode)
	}
	facts := switchFactsBySelector(r, r.Declaration(gitCommandDir, "Prepared.keepFacts").Node)
	r.Expect(len(facts), "keepFacts entries")
	for _, vocabulary := range []string{"KeepCause", "EntryKind"} {
		for _, name := range sortedKeys(typedConsts(r, privateGitDir, vocabulary)) {
			fact := facts[name]
			if fact == "" {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "privategit.%s has no fact in Prepared.keepFacts", name)
				continue
			}
			if !slices.Contains(policy.RequiresFacts, "paintedwolf."+fact) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s does not use %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
			if !strings.Contains(policy.Cause, "{% if paintedwolf."+fact+" %}") {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has no words for %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
			if !slices.ContainsFunc(policy.Scenarios, func(s guidance.ScenarioEntry) bool { return s.Vars[fact] == true }) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has no scenario for %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
		}
	}
}

// switchFactsBySelector reads switch cases of the form:
//
//	case privategit.<Const>:
//	    facts["<fact>"] = true
func switchFactsBySelector(r *invariants.Run, node ast.Node) map[string]string {
	out := map[string]string{}
	ast.Inspect(node, func(n ast.Node) bool {
		clause, ok := n.(*ast.CaseClause)
		if !ok || len(clause.List) != 1 || len(clause.Body) != 1 {
			return true
		}
		sel, isConst := clause.List[0].(*ast.SelectorExpr)
		assign, isAssign := clause.Body[0].(*ast.AssignStmt)
		if !isConst || !isAssign || len(assign.Lhs) != 1 {
			return true
		}
		idx, isIndex := assign.Lhs[0].(*ast.IndexExpr)
		if !isIndex {
			return true
		}
		lit, isLiteral := idx.Index.(*ast.BasicLit)
		if !isLiteral || lit.Kind != token.STRING {
			r.ReportAt(assign.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(assign.Pos())}, "expected a string literal fact name")
			return false
		}
		fact, err := strconv.Unquote(lit.Value)
		r.Must(err)
		out[sel.Sel.Name] = fact
		return false
	})
	return out
}
