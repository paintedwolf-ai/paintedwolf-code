package graph

import (
	"context"
	"path"
	"strings"
)

// GoModuleView supplies requirements from the same authorized inventory.
// No module search, version selection or artifact resolution occurs here.
type GoModuleView interface {
	View
	GoRequirements(context.Context) (GoRequirements, error)
}
type GoRequirements struct {
	Digest string
	Direct map[string]GoRequirement
}
type GoRequirement struct {
	Version string
	Line    int
}

func goEvidence(ctx context.Context, a *analysis) error {
	if a.requirements.Digest == "" || len(a.omissions) != 0 {
		return nil
	}
	for _, d := range a.docs {
		if d.unit.file.Lang != "go" || path.Dir(d.unit.file.Path) != "." || strings.HasSuffix(d.unit.file.Path, "_test.go") {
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
			req, ok := a.requirements.Direct[name]
			if !ok || req.Line <= 0 || !strings.HasPrefix(req.Version, "v") || !exactRelease(req.Version[1:]) {
				continue
			}
			d.packageFact(j, "go", "require", "", packageWitness{name, req.Version, "go.mod", a.requirements.Digest, req.Line})
		}
	}
	return nil
}
