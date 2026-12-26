package forbiddencalls

import (
	"go/ast"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolContractPackageDir = "internal/toolcontract"
	conditionsPackageDir   = "internal/conditions"
	settingsPackageDir     = "internal/settings"
)

var writeClassification = []invariants.Invariant{{
	// Deciding whether a tool call writes files belongs to toolcontract.WritesFiles.
	// No package outside internal/toolcontract may re-derive that answer by combining
	// MutatesContent / IsPathMutatingTool with the file-change contract fields.
	Name: "write-classification-single-owner",
	Anchors: []invariants.Anchor{
		invariants.Func(toolContractPackageDir, "WritesFiles"),
		invariants.Func(toolContractPackageDir, "MutatesContent"),
		invariants.Func(settingsPackageDir, "IsPathMutatingTool"),
	},
	Check: checkWriteClassificationSingleOwner,
}}

func checkWriteClassificationSingleOwner(r *invariants.Run) {
	toolContractPkg := r.TypedPackage(toolContractPackageDir)
	settingsPkg := r.TypedPackage(settingsPackageDir)

	var conditionsCalls, settingsCalls int

	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if len(pkg.Files) == 0 || pkg.Info == nil {
			continue
		}
		dir := pkg.Files[0].Dir
		if dir == toolContractPackageDir || strings.HasPrefix(dir, toolContractPackageDir+"/") ||
			dir == "internal/nativemanifest" || dir == "cmd/codegen-native-tool-contracts" {
			continue
		}
		for i, syntax := range pkg.Syntax() {
			file := pkg.Files[i]
			for _, decl := range syntax.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				var usesMutationAxis, usesFileChangeAxis bool
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.CallExpr:
						res := r.ResolveCall(file, node)
						if !res.IsResolved() {
							return true
						}
						switch {
						case res.Object.Is(toolContractPkg.Path, "WritesFiles"):
							if dir == conditionsPackageDir {
								conditionsCalls++
							}
							if dir == settingsPackageDir {
								settingsCalls++
							}
						case res.Object.Is(settingsPkg.Path, "IsPathMutatingTool"):
							r.ReportAt(node.Pos(), "%s calls settings.IsPathMutatingTool; call toolcontract.WritesFiles with the call's arguments instead", fn.Name.Name)
						case res.Object.Is(toolContractPkg.Path, "MutatesContent"):
							usesMutationAxis = true
						case res.Object.Is(toolContractPkg.Path, "FileDestination"):
							usesFileChangeAxis = true
						}
					case *ast.SelectorExpr:
						if sel := pkg.Info.Selections[node]; sel != nil {
							switch sel.Obj().Name() {
							case "FileChangeWhenArg", "LandsWorkerFiles":
								usesFileChangeAxis = true
							}
						}
						if obj := pkg.Info.ObjectOf(node.Sel); obj != nil && obj.Pkg() != nil &&
							obj.Pkg().Path() == toolContractPkg.Types.Path() && obj.Name() == "CapabilityFileChange" {
							usesFileChangeAxis = true
						}
					}
					return true
				})
				if usesMutationAxis && usesFileChangeAxis {
					r.ReportAt(fn.Pos(), "%s combines content/path mutation checks with file-change contract fields; call toolcontract.WritesFiles instead", fn.Name.Name)
				}
			}
		}
	}

	r.Expect(conditionsCalls, "internal/conditions calls to toolcontract.WritesFiles")
	r.Expect(settingsCalls, "internal/settings calls to toolcontract.WritesFiles")
}
