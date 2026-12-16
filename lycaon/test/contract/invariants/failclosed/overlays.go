package failclosed

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const securityOverlayDir = "internal/securityoverlay"

// hostFileReads are the calls through which a package reads a device or
// project file, the source of every overlay layer.
var hostFileReads = map[string]bool{"ReadFile": true, "ReadDir": true, "Open": true}

// A package that reads a bundled security catalog (it names a config path
// under the security host directory) and also reads host files merges an
// overlay into that catalog. Every such package merges through the
// securityoverlay package, whose merges add new IDs or add set members and
// refuse an entry that reuses an ID, so no overlay replaces or loosens what
// the bundled catalog declares.
func securityOverlaysOnlyTighten(r *invariants.Run) {
	configPkg := r.TypedPackage("config")
	host, ok := configPkg.Types.Scope().Lookup("SecurityHost").(*types.Const)
	if !ok {
		r.Fatalf("config.SecurityHost is not a constant")
	}
	prefix := constant.StringVal(host.Val())
	overlayPkg := r.TypedPackage(securityOverlayDir).Types
	selected := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == overlayPkg || pkg.Types == configPkg.Types {
			continue
		}
		var readsCatalog, readsHost, merges bool
		for _, obj := range pkg.Info.Uses {
			switch o := obj.(type) {
			case *types.Const:
				if o.Pkg() == configPkg.Types && o.Val().Kind() == constant.String && strings.HasPrefix(constant.StringVal(o.Val()), prefix) {
					readsCatalog = true
				}
			case *types.Func:
				if o.Pkg() == nil {
					continue
				}
				if o.Pkg().Path() == "os" && hostFileReads[o.Name()] {
					readsHost = true
				}
				if o.Pkg() == overlayPkg {
					merges = true
				}
			}
		}
		if !readsCatalog || !readsHost {
			continue
		}
		selected++
		dir := strings.TrimPrefix(pkg.Path, r.Go().Module+"/")
		if merges || r.Exempt(dir) {
			continue
		}
		pos := pkg.Syntax()[0].Package
		for _, file := range pkg.Syntax() {
			if !ast.IsGenerated(file) {
				pos = file.Package
				break
			}
		}
		r.ReportAt(pos, "%s reads a bundled security catalog and host files but merges no overlay through securityoverlay", dir)
	}
	r.Expect(selected, "packages that read a bundled security catalog and host files")
}
