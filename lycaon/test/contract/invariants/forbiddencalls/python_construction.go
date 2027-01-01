package forbiddencalls

import (
	"bytes"
	"go/ast"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var pythonConstruction = []invariants.Invariant{{
	Name:  "portable-python-runtime-construction-verifies-the-image",
	Claim: "Portable Python runtime construction verifies its image before use.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/pythonruntime", "NewVerifiedRuntime"),
		invariants.Func("internal/portablepython", "NewService"),
	},
	Check: checkPythonRuntimeConstruction,
}, {
	Name:    "portable-python-verification-result-is-construction-local",
	Claim:   "Image verification cannot be reused outside its runtime construction.",
	Anchors: []invariants.Anchor{invariants.Func("internal/pythonruntime", "verifyImageInternal")},
	Exempt: []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/pythonruntime/manifest.go:verifyImageInternal",
		Reason: "The verifier returns a fresh proof to the constructor.",
	}},
	Check: checkPythonVerificationScope,
}, {
	// Whether a test may skip for a missing Python has one answer. A test that
	// reads the requirement itself can pass a run that asked for Python.
	Name:    "bundled-python-requirement-has-one-reader",
	Claim:   "One function decides whether a test may skip for a missing bundled Python.",
	Anchors: []invariants.Anchor{invariants.Func("internal/testutil/bundledpython", "Required")},
	Exempt: append(installedPythonQualification(
		"test/contract/portablepython/native_qual_test.go:newNativeQualService",
		"test/contract/portablepython/py10_workflows_test.go:newPY10Service",
		"test/contract/portablepython/py11_workflows_test.go:newPY11Service",
		"test/contract/portablepython/py12_workflows_test.go:newPY12Service",
		"test/contract/portablepython/py13_numeric_test.go:newPY13Service",
	), invariants.Exemption{Call: "check", Finding: "violation", Key: "test/smoke/installed/database_test.go:TestInstalledSessionDatabase",
		Reason: "runs only where a job asks for the installed app; naming an image must not start it",
	}),
	Check: checkBundledPythonRequirement,
}}

func installedPythonQualification(sites ...string) []invariants.Exemption {
	out := make([]invariants.Exemption, 0, len(sites))
	for _, site := range sites {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: site, Reason: "qualifies an installed product, where naming an image or engine is the error"})
	}
	return out
}

func checkBundledPythonRequirement(r *invariants.Run) {
	const requirement = "PW_REQUIRE_NATIVE_QUAL"
	for _, f := range r.GoFiles(invariants.AnyGo, testDirs...) {
		if invariants.Under(f, "internal/testutil/bundledpython") || !canName(f, "os") || !bytes.Contains(f.Bytes(), []byte(requirement)) {
			continue
		}
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			call, ok := ref.Node.(*ast.CallExpr)
			if ref.Use != invariants.RefCall || !ok || len(call.Args) != 1 {
				return
			}
			if name, _ := invariants.LiteralString(call.Args[0]); name == requirement {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "decides alone whether the bundled Python is required; use bundledpython")
			}
		},
			invariants.Identity{Pkg: "os", Name: "Getenv"},
			invariants.Identity{Pkg: "os", Name: "LookupEnv"},
		)
	}
}

// Classify factories by their result type so a new backend is covered without
// registering its constructor name. Function values count as uses as well.
func checkPythonRuntimeConstruction(r *invariants.Run) {
	program := r.Types()
	runtimePkg := program.Packages[r.Go().Module+"/internal/pythonruntime"].Types
	scope := runtimePkg.Scope()
	contract := scope.Lookup("Runtime")
	if contract == nil {
		r.Fatalf("pythonruntime.Runtime is missing")
	}
	iface, ok := contract.Type().Underlying().(*types.Interface)
	if !ok || iface.NumMethods() == 0 {
		r.Fatalf("pythonruntime.Runtime must be a nonempty interface")
	}
	verified := scope.Lookup("NewVerifiedRuntime")
	service := r.Go().Module + "/internal/portablepython"
	uses := 0
	for _, path := range program.Order {
		pkg := program.Packages[path]
		if !slices.Contains(pkg.Types.Imports(), runtimePkg) {
			continue
		}
		for id, obj := range pkg.Info.Uses {
			fn, ok := obj.(*types.Func)
			if !ok || fn.Pkg() != runtimePkg {
				continue
			}
			if fn == verified {
				if path == service {
					uses++
				}
				continue
			}
			results := fn.Signature().Results()
			for i := range results.Len() {
				if types.Implements(results.At(i).Type(), iface) {
					r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: fn.FullName()}, "use pythonruntime.NewVerifiedRuntime to obtain a runtime outside pythonruntime; %s also returns a runtime", fn.Name())
					break
				}
			}
		}
	}
	r.Expect(uses, "verified runtime construction in portablepython")
}

// Keep the verification result internal to construction. Package declarations
// include aliases, stored fields and inferred package variable initializers.
func checkPythonVerificationScope(r *invariants.Run) {
	pkg := r.Types().Packages[r.Go().Module+"/internal/pythonruntime"]
	scope := pkg.Types.Scope()
	verify := scope.Lookup("verifyImageInternal").(*types.Func)
	results := verify.Signature().Results()
	if results.Len() == 0 {
		r.Fatalf("image verifier has no result")
	}
	result := types.Unalias(results.At(0).Type())
	if ptr, ok := result.(*types.Pointer); ok {
		result = types.Unalias(ptr.Elem())
	}
	named, ok := result.(*types.Named)
	if !ok || named.Obj().Pkg() != pkg.Types || named.Obj().Exported() {
		r.Fatalf("image verifier result must be a private package type")
	}
	proof := named.Obj()
	proofID, _, okProof := invariants.IdentityOf(proof)
	verifyID, _, okVerify := invariants.IdentityOf(verify)
	if !okProof || !okVerify {
		r.Fatalf("image verifier or result type has no package identity")
	}
	for i, syntax := range pkg.Syntax() {
		f := pkg.Files[i]
		for _, decl := range syntax.Decls {
			fn, isFunc := decl.(*ast.FuncDecl)
			region := ast.Node(decl)
			if isFunc {
				// Local variables and private construction helper parameters may
				// carry the result. Only the verifier returns a fresh one.
				region = fn.Type
				if !fn.Name.IsExported() {
					if fn.Type.Results == nil {
						continue
					}
					region = fn.Type.Results
				}
			}
			r.RefsTo(f, region, func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "keep the verified image local to runtime construction")
			}, proofID, verifyID)
		}
	}
}
