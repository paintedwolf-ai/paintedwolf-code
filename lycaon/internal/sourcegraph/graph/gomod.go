package graph

import (
	"context"
	"path"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// goRequirements are the direct requirements of a go.mod that select the
// versions they name. No module search, version selection or artifact
// resolution occurs here.
type goRequirements struct {
	digest string
	direct map[string]goRequirement
}

type goRequirement struct {
	version string
	line    int
}

func requirementsOf(f *modfile.File, digest string) goRequirements {
	var none goRequirements
	if module.CheckPath(f.Module.Mod.Path) != nil || len(f.Replace)+len(f.Exclude)+len(f.Tool)+len(f.Retract)+len(f.Ignore) != 0 {
		return none
	}
	result := goRequirements{digest: digest, direct: map[string]goRequirement{}}
	seen := map[string]bool{}
	for _, r := range f.Require {
		if seen[r.Mod.Path] || r.Mod.Path == f.Module.Mod.Path || module.Check(r.Mod.Path, r.Mod.Version) != nil || module.CanonicalVersion(r.Mod.Version) != r.Mod.Version {
			return none
		}
		seen[r.Mod.Path] = true
		if !r.Indirect {
			result.direct[r.Mod.Path] = goRequirement{r.Mod.Version, r.Syntax.Start.Line}
		}
	}
	return result
}

// goEvidence reads the root module's requirements. A workspace or a vendor
// tree may select other versions.
func goEvidence(ctx context.Context, a *analysis) error {
	g := a.layout.golang
	main := g.modules["."]
	if main == nil || main.requirements.digest == "" || g.workspaces["."] != nil || a.layout.unread["go.work"] != "" || g.vendors["."] || len(a.omissions) != 0 {
		return nil
	}
	for _, d := range a.docs {
		if d.unit.file.Lang != "go" || path.Dir(d.unit.file.Path) != "." || isGoTest(d.unit.file.Path) {
			continue
		}
		for i, n := range d.unit.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if n.Kind != "import_spec" || d.unit.field(i, "name") >= 0 {
				continue
			}
			j := d.unit.field(i, "path")
			literal := d.unit.raw(j)
			if len(literal) < 3 || len(literal) > 512 || literal[0] != '"' || literal[len(literal)-1] != '"' {
				continue
			}
			name := literal[1 : len(literal)-1]
			req, ok := main.requirements.direct[name]
			if !ok || req.line <= 0 || !exactRelease(req.version[1:]) {
				continue
			}
			d.packageFact(j, "go", "require", "", packageWitness{name, req.version, "go.mod", main.requirements.digest, req.line})
		}
	}
	return nil
}
