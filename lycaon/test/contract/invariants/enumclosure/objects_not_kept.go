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
	Name: "every-cause-of-objects-not-kept-is-told",
	Anchors: []invariants.Anchor{
		invariants.Decl(privateGitDir, "KeepCause"),
		invariants.Decl(privateGitDir, "EntryKind"),
		invariants.Decl(gitCommandDir, "keepCauseFacts"),
		invariants.Decl(gitCommandDir, "tooManyFacts"),
	},
	Check: everyCauseOfObjectsNotKeptIsTold,
}

func everyCauseOfObjectsNotKeptIsTold(r *invariants.Run) {
	policy, ok := invariants.HintConfig(r.Corpus).HintCodes[objectsNotKeptCode]
	if !ok {
		r.Fatalf("%s is not a policy", objectsNotKeptCode)
	}
	for registry, vocabulary := range map[string]string{"keepCauseFacts": "KeepCause", "tooManyFacts": "EntryKind"} {
		facts := stringsBySelector(r, r.Declaration(gitCommandDir, registry).Node)
		r.Expect(len(facts), registry+" entries")
		for _, name := range sortedKeys(typedConsts(r, privateGitDir, vocabulary)) {
			fact := facts[name]
			if fact == "" {
				r.Report("privategit.%s has no fact in %s", name, registry)
				continue
			}
			if !slices.Contains(policy.RequiresFacts, "paintedwolf."+fact) {
				r.Report("%s does not use %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
			if !strings.Contains(policy.Cause, "{% if paintedwolf."+fact+" %}") {
				r.Report("%s has no words for %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
			if !slices.ContainsFunc(policy.Scenarios, func(s guidance.ScenarioEntry) bool { return s.Vars[fact] == true }) {
				r.Report("%s has no scenario for %s, the fact of privategit.%s", objectsNotKeptCode, fact, name)
			}
		}
	}
}

// stringsBySelector reads a map literal from qualified constants to string literals.
func stringsBySelector(r *invariants.Run, node ast.Node) map[string]string {
	out := map[string]string{}
	ast.Inspect(node, func(n ast.Node) bool {
		entry, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		key, isConst := entry.Key.(*ast.SelectorExpr)
		value, isLiteral := entry.Value.(*ast.BasicLit)
		if !isConst || !isLiteral || value.Kind != token.STRING {
			r.ReportAt(entry.Pos(), "expected a constant and its fact name")
			return false
		}
		fact, err := strconv.Unquote(value.Value)
		r.Must(err)
		out[key.Sel.Name] = fact
		return false
	})
	return out
}
