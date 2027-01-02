package closure

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolContractDir      = "internal/toolcontract"
	toolReachDir         = "internal/toolreach"
	nativeOperationsYAML = "lycaon/config/packs/painted-wolf/platform/tools/native-operations.yaml"
)

// contractReader says which contracts the code that reads a fact is given.
type contractReader int

const (
	// readsCalls is given the tool an agent called.
	readsCalls contractReader = iota
	// readsOperations is also given the operations a command reaches.
	readsOperations
)

// contractFieldReaders covers every field of toolcontract.Contract, so a new
// field has to say who reads it.
var contractFieldReaders = map[string]contractReader{
	"Owner":                  readsOperations,
	"Reversibility":          readsOperations,
	"Batch":                  readsCalls,
	"BatchConcurrencyLimit":  readsCalls,
	"Lifecycle":              readsOperations,
	"AskAllowed":             readsCalls,
	"Capabilities":           readsOperations,
	"FileChangeWhenArg":      readsCalls,
	"ChunkablePayload":       readsOperations,
	"SurveyNeutral":          readsCalls,
	"SessionScope":           readsOperations,
	"SocketArg":              readsOperations,
	"BoundedInProcess":       readsOperations,
	"SecretReferenceSurface": readsOperations,
	"SecretReferenceArgs":    readsOperations,
	"KeystrokeArg":           readsCalls,
	"DisplayOnlyArgs":        readsCalls,
}

// operationClasses are read where a command's operations are decided. Every
// other class is only asked about the tool an agent called.
var operationClasses = []string{"ClassProcessControl"}

var toolContractRules = []invariants.Invariant{
	{
		Name:  "tool-contract-facts-have-members",
		Claim: "Every field, value and class a tool contract can carry is set on at least one tool or operation that its reader can be given.",
		Anchors: []invariants.Anchor{
			invariants.Decl(toolContractDir, "Contract"),
			invariants.Decl(toolContractDir, "compiledContracts"),
			invariants.Decl(toolContractDir, "compiledClassMembers"),
		},
		Exempt: []invariants.Exemption{
			{Key: "SecretReferenceSurface=SecretSurfaceMCP", Reason: "MCP tools get their contract when they are registered, outside the catalog"},
		},
		Check: toolContractFactsHaveMembers,
	},
	{
		Name:  "tool-reach-is-asked-about-catalog-tools",
		Claim: "Every question about the current request's tool reach names a tool the catalog offers.",
		Anchors: []invariants.Anchor{
			invariants.Decl(toolReachDir, "Request"),
			invariants.Decl(toolContractDir, "compiledContracts"),
		},
		Check: toolReachIsAskedAboutCatalogTools,
	},
}

// operationNames reads the operations a command can reach. An agent never
// calls them as tools.
func operationNames(r *invariants.Run) map[string]bool {
	var doc struct {
		Operations map[string][]string `yaml:"operations"`
	}
	r.Must(yaml.Unmarshal(r.Bytes(nativeOperationsYAML), &doc))
	names := map[string]bool{}
	for _, group := range doc.Operations {
		for _, name := range group {
			names[name] = true
		}
	}
	r.Expect(len(names), "operations in "+nativeOperationsYAML)
	return names
}

// Every field, value and class a tool contract can carry is set on at least
// one tool or operation that its reader can be given.
func toolContractFactsHaveMembers(r *invariants.Run) {
	operations := operationNames(r)
	set, values := compiledContractFacts(r, operations)

	scope := r.TypedPackage(toolContractDir).Types.Scope()
	contract, ok := scope.Lookup("Contract").Type().Underlying().(*types.Struct)
	if !ok {
		r.Fatalf("%s.Contract is not a struct", toolContractDir)
	}
	r.Expect(contract.NumFields(), "contract fields")
	fields := map[string]bool{}
	for i := range contract.NumFields() {
		field := contract.Field(i)
		name := field.Name()
		fields[name] = true
		reader, declared := contractFieldReaders[name]
		if !declared {
			r.ReportAt(field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "Contract.%s does not say who reads it; add it to contractFieldReaders", name)
			continue
		}
		if !set[reader][name] {
			r.ReportAt(field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "no tool that the reader of Contract.%s can be given sets it", name)
			continue
		}
		for _, value := range declaredValues(scope, field.Type()) {
			key := name + "=" + value.Name()
			if !values[reader][key] && !r.Exempt(key) {
				r.ReportAt(value.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "no tool that the reader of Contract.%s can be given has the value %s", name, value.Name())
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(contractFieldReaders)) {
		if !fields[name] {
			r.ReportAt(scope.Lookup("Contract").Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "contractFieldReaders names %s, which Contract does not have", name)
		}
	}
	toolClassesHaveMembers(r, scope, operations)
}

func toolClassesHaveMembers(r *invariants.Run, scope *types.Scope, operations map[string]bool) {
	members := map[string][]string{}
	for _, row := range mapRows(r, "compiledClassMembers") {
		class, ok := row.Key.(*ast.Ident)
		if !ok {
			r.Fatalf("compiledClassMembers has a key that is not a Class constant")
		}
		lit, ok := row.Value.(*ast.CompositeLit)
		if !ok {
			r.Fatalf("compiledClassMembers[%s] is not a list", class.Name)
		}
		for _, elt := range lit.Elts {
			members[class.Name] = append(members[class.Name], stringLiteral(r, elt))
		}
	}
	classObj := scope.Lookup("Class")
	if classObj == nil {
		r.Fatalf("%s.Class not found", toolContractDir)
	}
	classes := declaredValues(scope, classObj.Type())
	r.Expect(len(classes), "Class constants")
	for _, class := range classes {
		reachable := members[class.Name()]
		if !slices.Contains(operationClasses, class.Name()) {
			reachable = slices.DeleteFunc(slices.Clone(reachable), func(name string) bool { return operations[name] })
		}
		if len(reachable) == 0 && !r.Exempt(class.Name()) {
			r.ReportAt(class.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: class.Name()}, "no tool that the readers of %s can be given is a member", class.Name())
		}
	}
}

// compiledContractFacts returns, for each reader, the fields set on a contract
// it can be given and the named values they hold.
func compiledContractFacts(r *invariants.Run, operations map[string]bool) (set, values map[contractReader]map[string]bool) {
	set = map[contractReader]map[string]bool{readsCalls: {}, readsOperations: {}}
	values = map[contractReader]map[string]bool{readsCalls: {}, readsOperations: {}}
	for _, row := range mapRows(r, "compiledContracts") {
		lit, ok := row.Value.(*ast.CompositeLit)
		if !ok {
			r.Fatalf("compiledContracts has a row that is not a contract")
		}
		readers := []contractReader{readsCalls, readsOperations}
		if operations[stringLiteral(r, row.Key)] {
			readers = readers[1:]
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				r.Fatalf("compiledContracts has a contract without field names")
			}
			field := kv.Key.(*ast.Ident).Name
			if zeroLiteral(kv.Value) {
				continue
			}
			for _, reader := range readers {
				set[reader][field] = true
				ast.Inspect(kv.Value, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						values[reader][field+"="+id.Name] = true
					}
					return true
				})
			}
		}
	}
	return set, values
}

// declaredValues returns the constants of typ below scope. An empty string is
// how a contract leaves a field out, so it needs no member.
func declaredValues(scope *types.Scope, typ types.Type) []*types.Const {
	named, ok := typ.(*types.Named)
	if !ok {
		return nil
	}
	var out []*types.Const
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !types.Identical(c.Type(), named) {
			continue
		}
		if c.Val().Kind() == constant.String && constant.StringVal(c.Val()) == "" {
			continue
		}
		out = append(out, c)
	}
	return out
}

func mapRows(r *invariants.Run, name string) []*ast.KeyValueExpr {
	var rows []*ast.KeyValueExpr
	ast.Inspect(r.Declaration(toolContractDir, name).Node, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		for _, elt := range lit.Elts {
			if row, ok := elt.(*ast.KeyValueExpr); ok {
				rows = append(rows, row)
			}
		}
		return false
	})
	r.Expect(len(rows), name+" rows")
	return rows
}

func zeroLiteral(expr ast.Expr) bool {
	switch v := expr.(type) {
	case *ast.BasicLit:
		return v.Value == "0" || v.Value == `""`
	case *ast.Ident:
		return v.Name == "false" || v.Name == "nil"
	default:
		return false
	}
}

func stringLiteral(r *invariants.Run, expr ast.Expr) string {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		r.Fatalf("a compiled tool table names a tool without a string literal")
	}
	value, err := strconv.Unquote(lit.Value)
	r.Must(err)
	return value
}

// A question about the current request names a tool the catalog offers. For
// any other name the answer never changes.
func toolReachIsAskedAboutCatalogTools(r *invariants.Run) {
	operations := operationNames(r)
	tools := map[string]bool{}
	for _, row := range mapRows(r, "compiledContracts") {
		if name := stringLiteral(r, row.Key); !operations[name] {
			tools[name] = true
		}
	}
	asked := 0
	for _, pkg := range r.TypedPackages("internal") {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				for _, arg := range toolArguments(pkg.Info, call) {
					value := pkg.Info.Types[arg].Value
					if value == nil || value.Kind() != constant.String {
						continue
					}
					asked++
					if name := constant.StringVal(value); !tools[name] {
						r.ReportAt(arg.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "asks about %q, which the catalog does not offer", name)
					}
				}
				return true
			})
		}
	}
	r.Expect(asked, "questions about a named tool")
}

// toolArguments returns the arguments a toolreach.Request method takes as a
// tool name.
func toolArguments(info *types.Info, call *ast.CallExpr) []ast.Expr {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	method, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || method.Pkg() == nil || method.Pkg().Path() != "github.com/lycaon/lycaon/"+toolReachDir {
		return nil
	}
	signature := method.Type().(*types.Signature)
	if signature.Recv() == nil {
		return nil
	}
	if named, ok := signature.Recv().Type().(*types.Named); !ok || named.Obj().Name() != "Request" {
		return nil
	}
	var out []ast.Expr
	for i := range min(signature.Params().Len(), len(call.Args)) {
		if signature.Params().At(i).Name() == "tool" {
			out = append(out, call.Args[i])
		}
	}
	return out
}
