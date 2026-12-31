package failclosed

import (
	"go/ast"
	"go/constant"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const credentialFiles = "lycaon/config/packs/painted-wolf/security/host/credential-files.yaml" // #nosec G101 -- a catalog path

// credentialPlacesHaveOneList requires Go code to take the folders that hold
// credentials from credential-files.yaml. An executor with a list of its own
// refuses what the list names without knowing that a person can allow it. A list
// is a literal with two or more of the catalog's folders as elements. Not seen:
// a list built at run time, one spread over several literals or comparisons,
// and whether an executor that reads the catalog also reads the answer.
func credentialPlacesHaveOneList(r *invariants.Run) {
	places := map[string]bool{}
	doc := invariants.YAML(r, credentialFiles)
	for _, item := range doc.Child(r, "folders").Items(r) {
		places[strings.TrimPrefix(item.Key(), "**/")] = true
	}
	for _, item := range doc.Child(r, "files").Items(r) {
		if folder, name := path.Split(strings.TrimPrefix(item.Key(), "**/")); folder != "" && strings.Trim(name, "*") == "" {
			places[strings.TrimSuffix(folder, "/")] = true
		}
	}
	r.Expect(len(places), "credential folders in "+credentialFiles)
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				ast.Inspect(decl, func(n ast.Node) bool {
					list, ok := n.(*ast.CompositeLit)
					if !ok {
						return true
					}
					named := map[string]bool{}
					for _, element := range list.Elts {
						if pair, isPair := element.(*ast.KeyValueExpr); isPair {
							element = pair.Key
						}
						if value := pkg.Info.Types[element].Value; value != nil && value.Kind() == constant.String {
							if place := strings.Trim(constant.StringVal(value), "/"); places[place] {
								named[place] = true
							}
						}
					}
					key := pkg.Files[i].Site(list.Pos())
					id := invariants.ID{Call: "check", Finding: "violation", Key: key}
					if len(named) > 1 && !r.Exempt(id) {
						r.ReportAt(list.Pos(), id, "%s lists credential folders of its own; read them from the catalog", key)
					}
					return true
				})
			}
		}
	}
}
