package catalogload

import (
	"fmt"
	"path"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const detectionRoot = packRoot + "/security/host/detection-packs"

type detectionIndex struct {
	catalog *detectionpack.Catalog
	files   map[string]string
}

// Gather the same flat rule units as the pack loader. Keep their original
// paths because the matcher accepts both .yml and .yaml.
func detectionCatalog(r *invariants.Run) *detectionIndex {
	return invariants.FamilyPart(r.Corpus, "detection catalog", func() (*detectionIndex, error) {
		files := map[string]string{}
		var packs []detectionpack.Pack
		for _, manifest := range r.Glob(packRoot + "/*/host/detection-packs/*/pack.yaml") {
			dir := path.Dir(manifest)
			unit := detectionpack.PackFiles{DirName: path.Base(dir), Manifest: r.Bytes(manifest), Source: detectionpack.SourceBundled}
			for _, file := range r.Tree(dir, ".yml", ".yaml") {
				slug, ok := detectionpack.RuleRelSlug(file.Rel)
				if !ok {
					continue
				}
				key := unit.DirName + "/" + slug
				if old := files[key]; old != "" {
					return nil, fmt.Errorf("duplicate detection rule %s at %s and %s", key, old, dir+"/"+file.Rel)
				}
				files[key] = dir + "/" + file.Rel
				unit.Rules = append(unit.Rules, detectionpack.RuleFile{Name: path.Base(file.Rel), Body: file.Bytes()})
			}
			pack, warnings := detectionpack.ParsePack(unit)
			if pack == nil || len(warnings) != 0 {
				return nil, fmt.Errorf("%s: %v", manifest, warnings)
			}
			packs = append(packs, *pack)
		}
		catalog, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: r.Scratch(), Contributed: packs})
		if err != nil {
			return nil, err
		}
		return &detectionIndex{catalog: catalog, files: files}, nil
	})
}

func ruleSite(r *invariants.Run, p detectionpack.Pack, rule detectionpack.Rule, field string) snib.InputSite {
	key := p.ID + "/" + rule.Slug
	file := detectionCatalog(r).files[key]
	doc := invariants.YAML(r, file)
	line := doc.Node.Line
	for i := 0; i < len(doc.Node.Content); i += 2 {
		if doc.Node.Content[i].Value == field {
			line = doc.Node.Content[i+1].Line
			break
		}
	}
	return snib.InputSite{File: file, Line: line, Key: key}
}

func ruleYAML(r *invariants.Run, file string) map[string]any {
	var raw map[string]any
	r.Must(yaml.Unmarshal(r.Bytes(file), &raw))
	return raw
}

// ruleImages lists the lower-cased Image values a rule's selections name.
func ruleImages(r *invariants.Run, pack, slug string) []string {
	det, _ := ruleYAML(r, detectionCatalog(r).files[pack+"/"+slug])["detection"].(map[string]any)
	var out []string
	for key, value := range det {
		sel, ok := value.(map[string]any)
		if key == "condition" || !ok {
			continue
		}
		for field, v := range sel {
			if strings.Split(field, "|")[0] != "Image" {
				continue
			}
			switch x := v.(type) {
			case string:
				out = append(out, strings.ToLower(x))
			case []any:
				for _, item := range x {
					if s, ok := item.(string); ok {
						out = append(out, strings.ToLower(s))
					}
				}
			}
		}
	}
	return out
}

func eachRule(r *invariants.Run, visit func(p detectionpack.Pack, rule detectionpack.Rule)) {
	for _, p := range detectionCatalog(r).catalog.Packs {
		for _, rule := range p.Rules {
			visit(p, rule)
		}
	}
}

var detectionPacks = []invariants.Invariant{{
	Name:    "detection-pack-rules-are-supported",
	Claim:   "Shipped detection packs may only declare supported rules.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "LoadEffectiveDetectionPacks")},
	Check: func(r *invariants.Run) {
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			if !rule.Supported {
				r.ReportInput(ruleSite(r, p, rule, ""), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "").Key}, "%s/%s is unsupported: %s", p.ID, rule.Slug, rule.UnsupportedReason)
			}
		})
	},
}, {
	Name:    "provider-detection-packs-stay-point-precise",
	Claim:   "Provider detections must avoid duplicate rules for a selector axis.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/security/host/detection-packs/aws-cli")},
	Check: func(r *invariants.Run) {
		for _, pack := range []string{"aws-cli", "azure-cli", "gcloud-cli"} {
			dir := detectionRoot + "/" + pack + "/rules"
			uses := map[string]int{}
			for _, file := range r.Tree(dir, ".yml", ".yaml") {
				if strings.Contains(file.Rel, "/") {
					continue
				}
				name := dir + "/" + file.Rel
				det, _ := ruleYAML(r, name)["detection"].(map[string]any)
				for key := range det {
					if strings.HasPrefix(key, "verbs_") {
						uses[key]++
						if uses[key] > 1 {
							node := invariants.YAML(r, name).Child(r, "detection", key)
							r.ReportInput(snib.InputSite{File: name, Line: node.Node.Line, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s: %d rules share the %s axis", pack, uses[key], key)
						}
					}
				}
			}
		}
	},
}, {
	// A credential mint is informational; anything else escalates above low.
	Name:    "detection-pack-levels-are-not-inert",
	Claim:   "A detection rule level must activate the intended effect.",
	Anchors: []invariants.Anchor{invariants.Func("internal/detectionpack", "EffectFromTags")},
	Check: func(r *invariants.Run) {
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			if p.Source != detectionpack.SourceBundled && p.Source != detectionpack.SourceGenerated {
				return
			}
			mint := detectionpack.EffectFromTags(rule.Tags).MintsCredential
			low := rule.Level == detectionpack.LevelLow || rule.Level == detectionpack.LevelInformational
			if mint && rule.Level != detectionpack.LevelInformational || !mint && low {
				r.ReportInput(ruleSite(r, p, rule, "level"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "level").Key}, "%s/%s level %s is inert for its effect", p.ID, rule.Slug, rule.Level)
			}
		})
	},
}, {
	Name:    "detection-pack-rules-are-gate-shaped",
	Claim:   "Effect tags must designate exactly one local or external destination.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/detectionpack", "TagEffectExternal"), invariants.Decl("internal/detectionpack", "TagEffectLocal")},
	Check: func(r *invariants.Run) {
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			effect := detectionpack.EffectFromTags(rule.Tags)
			if effect.Tagged && !effect.MintsCredential && effect.External == effect.Local {
				r.ReportInput(ruleSite(r, p, rule, "tags"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "tags").Key}, "%s/%s must declare exactly one of %s and %s", p.ID, rule.Slug, detectionpack.TagEffectExternal, detectionpack.TagEffectLocal)
			}
		})
	},
}, {
	// High and critical rules are unrecoverable; lower levels are not.
	Name:    "detection-pack-level-matches-effect-class",
	Claim:   "Rule levels must agree with the reversibility of the declared effect.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/detectionpack", "TagEffectUnrecoverable")},
	Check: func(r *invariants.Run) {
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			effect := detectionpack.EffectFromTags(rule.Tags)
			if !effect.Tagged {
				return
			}
			switch rule.Level {
			case detectionpack.LevelCritical, detectionpack.LevelHigh:
				if !effect.Unrecoverable {
					r.ReportInput(ruleSite(r, p, rule, "level"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "level").Key}, "%s/%s is %s but not unrecoverable", p.ID, rule.Slug, rule.Level)
				}
			case detectionpack.LevelMedium, detectionpack.LevelLow, detectionpack.LevelInformational:
				if effect.Unrecoverable {
					r.ReportInput(ruleSite(r, p, rule, "level"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "level").Key}, "%s/%s is %s but unrecoverable; it belongs at high or critical", p.ID, rule.Slug, rule.Level)
				}
			}
		})
	},
}, {
	Name:    "detection-pack-images-name-no-launchers",
	Claim:   "Detection images must exclude launcher wrappers.",
	Anchors: []invariants.Anchor{invariants.Func("internal/detectionpack", "LoadCatalog")},
	Check: func(r *invariants.Run) {
		wrappers := []string{"npx", "bunx", "aws-vault", "sudo", "env", "doppler", "op"}
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			for _, img := range ruleImages(r, p.ID, rule.Slug) {
				if contains(wrappers, img) {
					r.ReportInput(ruleSite(r, p, rule, "detection"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "detection").Key}, "%s/%s Image lists the wrapper %s", p.ID, rule.Slug, img)
				}
			}
		})
	},
}, {
	Name:    "detection-pack-equivalence-classes-are-complete",
	Claim:   "Each detection rule must include all members of an image class it selects.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/detectionpack", "Pack.Equivalents")},
	Check: func(r *invariants.Run) {
		eachRule(r, func(p detectionpack.Pack, rule detectionpack.Rule) {
			if len(p.Equivalents) == 0 {
				return
			}
			images := ruleImages(r, p.ID, rule.Slug)
			for canon, alts := range p.Equivalents {
				members := append([]string{canon}, alts...)
				named := false
				for _, m := range members {
					named = named || contains(images, m)
				}
				for _, m := range members {
					if named && !contains(images, m) {
						r.ReportInput(ruleSite(r, p, rule, "detection"), invariants.ID{Call: "check", Finding: "violation", Key: ruleSite(r, p, rule, "detection").Key}, "%s/%s Image list names the %s class but not %s", p.ID, rule.Slug, canon, m)
					}
				}
			}
		})
	},
}, {
	Name:    "sandbox-reject-codes-have-policy-copy",
	Claim:   "Sandbox rejection codes must map to policy copy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/isolation", "Outcomes")},
	Check: func(r *invariants.Run) {
		codes := []string{"VERIFY_UNVERIFIABLE", "WEB_SEARCH_HOST_DENIED"}
		for _, outcome := range isolation.Outcomes() {
			codes = append(codes, outcome.Code.String())
		}
		present := map[string]bool{}
		for _, file := range r.Glob(policyGlob) {
			present[strings.TrimSuffix(path.Base(file), ".yaml")] = true
		}
		for _, code := range codes {
			if !present[code] {
				r.ReportInput(snib.InputSite{File: packRoot, Key: code}, invariants.ID{Call: "check", Finding: "violation", Key: code}, "sandbox code %s has no policy copy", code)
			}
		}
	},
}, {
	// A rule about writing files selects on WrittenFile, never on a list of
	// tools paired with TargetFile, so future file-writing tools cannot be
	// missed silently.
	Name:    "detection-pack-file-write-rules-select-written-file",
	Claim:   "Detection-pack rules covering file writes select on WrittenFile rather than pairing a Tool list with TargetFile.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/security/host/detection-packs")},
	Check: func(r *invariants.Run) {
		for _, f := range r.Tree("lycaon/config/packs/painted-wolf/security/host/detection-packs", ".yml", ".yaml") {
			if !strings.Contains(f.Rel, "/rules/") {
				continue
			}
			var raw map[string]any
			if err := yaml.Unmarshal(f.Bytes(), &raw); err != nil {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: %v", f.Rel, err)
				continue
			}
			det, _ := raw["detection"].(map[string]any)
			var hasToolList, hasTargetFile, hasWrittenFile bool
			for key, value := range det {
				sel, ok := value.(map[string]any)
				if key == "condition" || !ok {
					continue
				}
				for field, v := range sel {
					base := strings.Split(field, "|")[0]
					if base == "TargetFile" {
						hasTargetFile = true
					}
					if base == "WrittenFile" {
						hasWrittenFile = true
					}
					if base == "Tool" {
						if list, ok := v.([]any); ok && len(list) > 1 {
							hasToolList = true
						}
					}
				}
			}
			if hasToolList && hasTargetFile {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s pairs a Tool list with TargetFile; select WrittenFile instead", f.Rel)
			}
			if strings.HasPrefix(f.Rel, "credential-stores/rules/") || strings.HasPrefix(f.Rel, "key-material/rules/") {
				if hasTargetFile || !hasWrittenFile {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s is a floor write rule and must select on WrittenFile rather than TargetFile", f.Rel)
				}
			}
		}
	},
}}
