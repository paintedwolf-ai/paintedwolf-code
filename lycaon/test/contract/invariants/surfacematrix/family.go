// Package surfacematrix checks stock profile declarations against the roles
// that depend on them. Contract tests exercise the resulting permissions.
package surfacematrix

import (
	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/profilematrix"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family checks tool grants and command effects on disk.
var Family = invariants.Family{Name: "surface-matrix", Invariants: []invariants.Invariant{{
	Name:    "tool-profiles-carry-their-tools",
	Claim:   "Each profile grants the declared tools and command effects so callers can rely on its access boundary.",
	Anchors: []invariants.Anchor{invariants.Func("internal/sandbox", "LoadToolProfiles"), invariants.Decl("test/contract/internal/profilematrix", "Rows")},
	Check:   checkProfiles,
}}}

func checkProfiles(r *invariants.Run) {
	profiles := invariants.ProfileFiles(r)
	paths := map[string]string{}
	for file, p := range profiles {
		if prev, ok := paths[p.ID]; ok {
			r.Fatalf("duplicate profile %s in %s and %s", p.ID, prev, file)
		}
		paths[p.ID] = file
	}
	for _, row := range profilematrix.Rows {
		file, ok := paths[row.ID]
		if !ok {
			pos := r.Declaration("test/contract/internal/profilematrix", "Rows").Node.Pos()
			r.ReportAt(pos, row.ID, "tool profile %s is not declared", row.ID)
			continue
		}
		checkGrants(r, file, profiles[file], row)
	}
}

func checkGrants(r *invariants.Run, file string, p sandbox.ToolProfile, row profilematrix.Row) {
	doc := invariants.YAML(r, file)
	site := func(key string, path ...string) snib.InputSite {
		node := doc.Node
		for _, part := range path {
			for i := 0; i+1 < len(node.Content); i += 2 {
				if node.Content[i].Value == part {
					node = node.Content[i+1]
					break
				}
			}
		}
		return snib.InputSite{File: file, Line: node.Line, Key: row.ID + ":" + key}
	}
	for _, check := range []struct {
		name  string
		tools []string
		have  map[string]bool
	}{
		{"grant", row.Grants, p.Tools},
		{"eager", row.Eager, p.StickyTools},
		{"deferred", row.Deferred, p.DeferredTools},
	} {
		for _, name := range check.tools {
			if !check.have[name] {
				r.ReportInput(site(check.name+":"+name, "tools", name), "%s lacks %s entry for %s", row.ID, check.name, name)
			}
		}
	}
	for _, name := range row.Denied {
		if p.Tools[name] {
			r.ReportInput(site("denied:"+name, "tools", name), "%s explicitly grants %s", row.ID, name)
		}
	}
	if row.Effects != nil {
		want, err := toolcontract.NewCommandEffects(row.Effects...)
		r.Must(err)
		if p.CommandEffects != want {
			r.ReportInput(site("effects", "command_effects"), "%s allows command effects %v, want %v", row.ID, p.CommandEffects.Classes(), want.Classes())
		}
	}
}
