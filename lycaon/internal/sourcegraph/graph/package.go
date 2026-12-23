package graph

import (
	"context"
	"strings"
)

const packageRelation = "package_evidence"

// A provider lowers only its own captured source and manifests. There is no
// resolver between roots: the authorized SQL attachment is the join boundary.
type packageProvider struct {
	construct, scope string
	collect          func(context.Context, *analysis) error
}

var packageProviders = map[string]packageProvider{
	"javascript": {"npm_esm", "scoped npm packages, static named imports and entry function exports", npmEvidence},
	"go":         {"go_requirement", "root module direct requirement, no export version", goEvidence},
	"json":       {"npm_manifest", "root package.json exact versions for scoped dependencies", nil},
}

func (a *analysis) packageEvidence(ctx context.Context) error {
	seen := map[string]bool{}
	for _, d := range a.docs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[d.unit.file.Lang] {
			continue
		}
		seen[d.unit.file.Lang] = true
		if p := packageProviders[d.unit.file.Lang]; p.collect != nil {
			if err := p.collect(ctx, a); err != nil {
				return err
			}
		}
	}
	return nil
}

type packageWitness struct {
	name, version string
	path, digest  string
	line          int
}

func (d *document) packageFact(i int, ecosystem, role, member string, w packageWitness) {
	n := d.unit.nodes[i]
	d.analysis.emit(packageRelation, ecosystem, w.name, w.version, member, role, d.unit.file.Path, int64(n.Line), int64(n.Column), int64(n.Start), int64(n.End), w.path, int64(w.line), d.unit.file.Digest, w.digest)
}

func exactRelease(s string) bool {
	if len(s) > 48 {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' || strings.Trim(part, "0123456789") != "" {
			return false
		}
	}
	return true
}
