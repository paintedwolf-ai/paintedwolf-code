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
	// through httpclient.Download or httpclient.FixedPublicDownload, and its
	// owning package must wire bounded retry through httpclient.DoRetry unless
	// a third-party library executes the client internally.
	Name: "download-egress-classes-use-httpclient-download",
	Anchors: []invariants.Anchor{
		invariants.Func(egressClassPackageDir, "All"),
		invariants.Func(httpClientPackageDir, "Download"),
		invariants.Func(httpClientPackageDir, "FixedPublicDownload"),
		invariants.Func(httpClientPackageDir, "DoRetry"),
		invariants.Func(httpClientPackageDir, "DefaultDownloadRetry"),
	},
	Exempt: []invariants.Exemption{{
		Key:    "internal/scan/drivers/library",
		Reason: "supplies httpclient.Download to upstream osv-scalibr advisory matcher; osv-scalibr executes HTTP requests internally",
	}},
	Check: checkDownloadEgressClassOwnership,
}}

func checkDownloadEgressClassOwnership(r *invariants.Run) {
	egressPkg := r.TypedPackage(egressClassPackageDir)
	httpClientPkg := r.TypedPackage(httpClientPackageDir)
	downloadFn := lookupPackageFunc(httpClientPkg.Types, "Download")
	fixedDownloadFn := lookupPackageFunc(httpClientPkg.Types, "FixedPublicDownload")
	doRetryFn := lookupPackageFunc(httpClientPkg.Types, "DoRetry")
	if downloadFn == nil || fixedDownloadFn == nil || doRetryFn == nil {
		r.Report("internal/httpclient is missing typed Download, FixedPublicDownload, or DoRetry symbols")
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
	ownerDirs := make(map[string]*invariants.TypedPackage)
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
		for _, syntax := range pkg.Syntax() {
			ast.Inspect(syntax, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee := pkg.Callee(call)
				if callee == nil || callee.Pkg() == nil || callee.Pkg() != httpClientPkg.Types {
					return true
				}
				for _, arg := range call.Args {
					classID, ok := referencedDownloadClass(pkg.Info, arg, downloadConsts)
					if !ok {
						continue
					}
					if callee != downloadFn && callee != fixedDownloadFn {
						r.ReportAt(call.Pos(), "HTTPDownload class %q must use httpclient.Download or FixedPublicDownload, not httpclient.%s", classID, callee.Name())
						continue
					}
					constructions++
					constructedClasses[classID] = true
					ownerDirs[dir] = pkg
				}
				return true
			})
		}
	}

	r.Expect(constructions, "httpclient download constructions for declared HTTPDownload classes")
	for id := range downloadClassIDs {
		if !constructedClasses[id] {
			r.Report("declared egressclass.HTTPDownload class %q has no httpclient.Download or FixedPublicDownload construction", id)
		}
	}

	for dir, pkg := range ownerDirs {
		if packageCallsFunc(pkg, doRetryFn) {
			continue
		}
		if !r.Exempt(dir) {
			r.Report("%s constructs a declared HTTPDownload client without invoking httpclient.DoRetry", dir)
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

func packageCallsFunc(pkg *invariants.TypedPackage, target *types.Func) bool {
	found := false
	for _, syntax := range pkg.Syntax() {
		ast.Inspect(syntax, func(n ast.Node) bool {
			if found {
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok && pkg.Callee(call) == target {
				found = true
				return false
			}
			return true
		})
	}
	return found
}
