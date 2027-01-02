package enumclosure

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const checkpointDir = "internal/layeredfs/checkpoint"

// Every exported Err* sentinel in internal/layeredfs/checkpoint has type
// checkpoint.Error and is explicitly handled in checkpointerrors.Classify rather
// than falling through to default or escaping as bare text.
var checkpointErrorsRule = invariants.Invariant{
	Name:  "checkpoint-sentinel-errors-are-typed-and-classified",
	Claim: "Every exported Err* sentinel in internal/layeredfs/checkpoint has type checkpoint.Error and is explicitly handled in checkpointerrors.Classify.",
	Anchors: []invariants.Anchor{
		invariants.Package(checkpointDir),
		invariants.Decl(checkpointDir, "Error"),
		invariants.Func("internal/worker/checkpointerrors", "Classify"),
	},
	Check: checkCheckpointSentinelErrors,
}

func checkCheckpointSentinelErrors(r *invariants.Run) {
	cpPkg := r.TypedPackage(checkpointDir)
	errTypeName, ok := cpPkg.Types.Scope().Lookup("Error").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.Error is not a type in the typed package", checkpointDir)
	}
	errType := errTypeName.Type()

	scope := cpPkg.Types.Scope()
	for _, name := range scope.Names() {
		if !strings.HasPrefix(name, "Err") {
			continue
		}
		switch obj := scope.Lookup(name).(type) {
		case *types.Const:
			if !types.Identical(obj.Type(), errType) {
				r.ReportAt(obj.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "checkpoint-error-type:" + name}, "checkpoint.%s must have type checkpoint.Error so landing boundaries can classify it by type", name)
			}
		case *types.Var:
			r.ReportAt(obj.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "checkpoint-error-var:" + name}, "checkpoint.%s must be a const of type checkpoint.Error so landing boundaries can classify it by type", name)
		}
	}

	declared := typedConsts(r, checkpointDir, "Error")
	targets := make([]invariants.Identity, 0, len(declared))
	for _, name := range sortedKeys(declared) {
		if id, _, ok := invariants.IdentityOf(declared[name]); ok {
			targets = append(targets, id)
		}
	}

	decl := r.Declaration("internal/worker/checkpointerrors", "Classify")
	fn, ok := decl.Node.(*ast.FuncDecl)
	if !ok || fn.Body == nil {
		r.Fatalf("internal/worker/checkpointerrors.Classify has no function body")
	}

	handled := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok || len(cc.List) == 0 {
			return true
		}
		for _, expr := range cc.List {
			r.RefsTo(decl.File, expr, func(ref invariants.Reference) {
				handled[ref.Object.Name] = true
			}, targets...)
		}
		return true
	})
	r.Expect(len(handled), "checkpoint.Error cases in checkpointerrors.Classify")

	for _, name := range sortedKeys(declared) {
		if !handled[name] {
			r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "checkpoint-error-unclassified:" + name}, "checkpoint.%s is not explicitly handled in internal/worker/checkpointerrors.Classify", name)
		}
	}
}
