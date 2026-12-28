package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	egressClassPackageDir = "internal/egressclass"
	httpClientPackageDir  = "internal/httpclient"
)

var downloadOwnership = []invariants.Invariant{{
	// Every declared egressclass.HTTPDownload class must construct its client
	// through httpclient.Download or httpclient.FixedPublicDownload rather than
	// a bounded, streaming, or feed constructor.
	Name:  "download-egress-classes-use-httpclient-download",
	Claim: "Every declared egressclass.HTTPDownload class must construct its client through httpclient.Download or httpclient.FixedPublicDownload rather than a bounded, streaming, or feed constructor.",
	Anchors: []invariants.Anchor{
		invariants.Func(egressClassPackageDir, "All"),
		invariants.Func(httpClientPackageDir, "Download"),
		invariants.Func(httpClientPackageDir, "FixedPublicDownload"),
	},
	Check: checkDownloadEgressClassOwnership,
}}

func checkDownloadEgressClassOwnership(r *invariants.Run) {
	egressPkg := r.TypedPackage(egressClassPackageDir)
	httpClientPkg := r.TypedPackage(httpClientPackageDir)
	downloadFn := lookupPackageFunc(httpClientPkg.Types, "Download")
	fixedDownloadFn := lookupPackageFunc(httpClientPkg.Types, "FixedPublicDownload")
	if downloadFn == nil || fixedDownloadFn == nil {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "internal/httpclient is missing typed Download or FixedPublicDownload symbols")
		return
	}

	downloadClassIDs := make(map[string]bool)
	for _, class := range egressclass.All() {
		if class.Transport == egressclass.HTTPDownload {
			downloadClassIDs[string(class.ID)] = true
		}
	}
	r.Expect(len(downloadClassIDs), "declared egressclass.HTTPDownload classes")

	downloadConsts := make(map[*types.Const]string)
	scope := egressPkg.Types.Scope()
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
			continue
		}
		id := constant.StringVal(c.Val())
		if downloadClassIDs[id] {
			downloadConsts[c] = id
		}
	}
	r.Expect(len(downloadConsts), "typed egressclass.HTTPDownload constants")

	constructedClasses := make(map[string]bool)
	constructions := 0

	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if len(pkg.Files) == 0 || pkg.Info == nil {
			continue
		}
		dir := pkg.Files[0].Dir
		if dir == egressClassPackageDir || strings.HasPrefix(dir, egressClassPackageDir+"/") ||
			dir == httpClientPackageDir || strings.HasPrefix(dir, httpClientPackageDir+"/") {
			continue
		}
		for i, syntax := range pkg.Syntax() {
			ast.Inspect(syntax, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				res := r.ResolveCall(pkg.Files[i], call)
				if !res.IsResolved() || res.Object.Pkg != httpClientPkg.Types.Path() {
					return true
				}
				for _, arg := range call.Args {
					classID, ok := referencedDownloadClass(pkg.Info, arg, downloadConsts)
					if !ok {
						continue
					}
					if !res.Object.Is(httpClientPkg.Path, downloadFn.Name()) && !res.Object.Is(httpClientPkg.Path, fixedDownloadFn.Name()) {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "HTTPDownload class %q must use httpclient.Download or FixedPublicDownload, not httpclient.%s", classID, res.Object.Name)
						continue
					}
					constructions++
					constructedClasses[classID] = true
				}
				return true
			})
		}
	}

	r.Expect(constructions, "httpclient download constructions for declared HTTPDownload classes")
	for id := range downloadClassIDs {
		if !constructedClasses[id] {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "declared egressclass.HTTPDownload class %q has no httpclient.Download or FixedPublicDownload construction", id)
		}
	}
}

func lookupPackageFunc(pkg *types.Package, name string) *types.Func {
	if pkg == nil {
		return nil
	}
	fn, _ := pkg.Scope().Lookup(name).(*types.Func)
	return fn
}

func referencedDownloadClass(info *types.Info, expr ast.Expr, downloadConsts map[*types.Const]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.Ident:
		if c, ok := info.Uses[e].(*types.Const); ok {
			id, found := downloadConsts[c]
			return id, found
		}
	case *ast.SelectorExpr:
		if c, ok := info.Uses[e.Sel].(*types.Const); ok {
			id, found := downloadConsts[c]
			return id, found
		}
	}
	return "", false
}
