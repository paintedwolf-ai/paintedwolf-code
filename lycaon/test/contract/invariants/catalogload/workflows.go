package catalogload

import (
	"fmt"
	"os"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/session/profiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

type workflowSet struct {
	raw   map[string]workflowdef.Manifest
	files map[string]string
}

// Keep declarations alongside their sources. Resolving a chain prunes
// unreachable phases, which would erase the very fault we want to see.
func declarations(r *invariants.Run) workflowSet {
	files := invariants.WorkflowFiles(r)
	return invariants.FamilyPart(r.Corpus, "workflow declarations", func() (workflowSet, error) {
		set := workflowSet{map[string]workflowdef.Manifest{}, map[string]string{}}
		for _, file := range files {
			m, err := workflowdef.ParseManifestYAML(r.Bytes(file))
			if err != nil {
				return workflowSet{}, fmt.Errorf("%s: %w", file, err)
			}
			key := workflowdef.ManifestKey(m.ID, m.Version)
			if prev := set.files[key]; prev != "" {
				return workflowSet{}, fmt.Errorf("duplicate workflow %s in %s and %s", key, prev, file)
			}
			set.raw[key], set.files[key] = m, file
		}
		return set, nil
	})
}

func (s workflowSet) resolved(r *invariants.Run) map[string]workflowdef.Manifest {
	return invariants.FamilyPart(r.Corpus, "resolved workflows", func() (map[string]workflowdef.Manifest, error) {
		return workflowdef.ResolveAllManifests(s.raw)
	})
}

func (s workflowSet) site(r *invariants.Run, key string) snib.InputSite {
	file := s.files[key]
	return snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: key}
}

// EachResolvedWorkflow pairs a resolved manifest with its declaration.
func EachResolvedWorkflow(r *invariants.Run, check func(snib.InputSite, workflowdef.Manifest)) {
	set := declarations(r)
	for key, m := range set.resolved(r) {
		check(set.site(r, key), m)
	}
}

// Inspect the declared predicate before schema validation can stop the load.
func eachPhase(r *invariants.Run, check func(snib.InputSite, workflowdef.PhaseDef)) {
	count := 0
	for _, file := range invariants.WorkflowFiles(r) {
		var doc struct {
			Phases []struct {
				ID           string   `yaml:"id"`
				CompleteWhen string   `yaml:"complete_when"`
				Gates        []string `yaml:"gates"`
			} `yaml:"phases"`
		}
		r.Must(yaml.Unmarshal(r.Bytes(file), &doc))
		for i, p := range doc.Phases {
			count++
			row := invariants.YAML(r, file).Child(r, "phases").Node.Content[i]
			check(snib.InputSite{File: file, Line: row.Line, Key: p.ID}, workflowdef.PhaseDef{ID: p.ID, CompleteWhen: p.CompleteWhen, Gates: p.Gates})
		}
	}
	r.Expect(count, "bundled workflow phases")
}

// configPathExists reports a "config/…" catalog path present on disk.
func configPathExists(r *invariants.Run, rel string) bool {
	_, err := os.Stat(r.Path("lycaon/config/" + strings.TrimPrefix(strings.TrimSpace(rel), "config/")))
	return err == nil
}

var workflows = []invariants.Invariant{{
	Name:    "workflow-manifest-rules-paths-exist",
	Claim:   "Manifest rule files must exist under the configuration tree.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "ResolveAllManifests")},
	Check: func(r *invariants.Run) {
		set := declarations(r)
		all := set.resolved(r)
		r.Expect(len(all), "workflow manifests")
		for key, m := range all {
			for _, rel := range m.Rules {
				if strings.TrimSpace(rel) != "" && !configPathExists(r, rel) {
					r.ReportInput(set.site(r, key), invariants.ID{Call: "check", Finding: "violation", Key: set.site(r, key).Key}, "%s: rules path %s does not exist", key, rel)
				}
			}
		}
	},
}, {
	Name:    "posture-registry-rules-paths-exist",
	Claim:   "Every posture rule path must exist in the repository.",
	Anchors: []invariants.Anchor{invariants.Func("internal/session/profiles", "LoadPostureRegistry")},
	Check: func(r *invariants.Run) {
		reg, err := profiles.LoadPostureRegistry()
		r.Must(err)
		postures := api.AllSessionPostureValues()
		r.Expect(len(postures), "session postures")
		for _, posture := range postures {
			spec, err := reg.Get(posture)
			r.Must(err)
			for _, rel := range spec.Rules {
				if !configPathExists(r, rel) {
					r.ReportInput(snib.InputSite{File: "lycaon/" + rel, Key: string(posture)}, invariants.ID{Call: "check", Finding: "violation", Key: string(posture)}, "posture %s: rules path %s does not exist", posture, rel)
				}
			}
		}
	},
}, {
	Name:    "workflow-injects-close-over-pack-dependencies",
	Claim:   "Every live workflow inject guidance template resolves within its owning pack's declared dependency closure.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "Resolve"), invariants.Func("internal/workflow/definition", "ResolveAllManifests")},
	Check:   workflowInjectsCloseOverPackDependencies,
}}

type corpusPack struct {
	id       string
	dir      string
	deps     []string
	guidance map[string]bool
}

func workflowInjectsCloseOverPackDependencies(r *invariants.Run) {
	const packRoot = "lycaon/config/packs/painted-wolf"
	packsByID := map[string]*corpusPack{}
	var packList []*corpusPack

	for _, f := range r.Tree(packRoot, ".yaml") {
		if !strings.HasSuffix(f.Rel, "/extension.yaml") && f.Rel != "extension.yaml" {
			continue
		}
		file := packRoot + "/" + f.Rel
		dir := strings.TrimSuffix(file, "extension.yaml")
		manifest, err := extpacks.ParseManifest(dir, r.Bytes(file))
		if err != nil {
			r.ReportInput(snib.InputSite{File: file, Line: 1, Key: "manifest-parse"}, invariants.ID{Call: "check", Finding: "violation", Key: "manifest-parse"}, "parse pack manifest %s: %v", file, err)
			continue
		}
		deps := make([]string, 0, len(manifest.Dependencies))
		for dep := range manifest.Dependencies {
			deps = append(deps, dep)
		}
		cp := &corpusPack{
			id:       manifest.ID,
			dir:      dir,
			deps:     deps,
			guidance: map[string]bool{},
		}
		packsByID[manifest.ID] = cp
		packList = append(packList, cp)
	}

	ownerOf := func(file string) *corpusPack {
		var best *corpusPack
		for _, cp := range packList {
			if strings.HasPrefix(file, cp.dir) {
				if best == nil || len(cp.dir) > len(best.dir) {
					best = cp
				}
			}
		}
		return best
	}

	for _, f := range r.Tree(packRoot, ".md") {
		file := packRoot + "/" + f.Rel
		cp := ownerOf(file)
		if cp == nil {
			continue
		}
		rel := strings.TrimPrefix(file, cp.dir)
		if stem, ok := strings.CutPrefix(rel, "guidance/"); ok && !strings.Contains(stem, "/") {
			cp.guidance[strings.TrimSuffix(stem, ".md")] = true
		}
	}

	closureHasGuidance := func(packID, stem string) bool {
		seen := map[string]bool{packID: true, extpacks.PlatformPackID: true}
		queue := []string{packID, extpacks.PlatformPackID}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			cp, ok := packsByID[cur]
			if !ok {
				continue
			}
			if cp.guidance[stem] {
				return true
			}
			for _, dep := range cp.deps {
				if !seen[dep] {
					seen[dep] = true
					queue = append(queue, dep)
				}
			}
		}
		return false
	}

	set := declarations(r)
	all := set.resolved(r)
	r.Expect(len(all), "workflow manifests")
	checked := 0
	for key, m := range all {
		file := set.files[key]
		if strings.Contains(file, "/archive/") {
			continue
		}
		owner := ownerOf(file)
		if owner == nil {
			site := set.site(r, key)
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: live workflow %s has no owning pack extension.yaml", key, file)
			continue
		}
		for _, inj := range m.Injects {
			render := strings.TrimSpace(inj.Render)
			// HintCode bindings deliver OAR hint copy via ResolvedInform.RenderHint rather than guidance/<render>.md.
			if render == "" || strings.TrimSpace(inj.HintCode) != "" {
				continue
			}
			checked++
			if !closureHasGuidance(owner.id, render) {
				site := set.site(r, key)
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s (%s) renders guidance/%s outside its declared dependency closure", key, owner.id, render)
			}
		}
	}
	r.Expect(checked, "workflow inject guidance references")
}
