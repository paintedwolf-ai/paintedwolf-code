package catalogload

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/test/contract/internal/catalogfixture"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const anchorCatalog = "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml"
const guidanceDir = "lycaon/config/packs/painted-wolf/platform/guidance"

// stockBindings holds the anchor registry and every stock workflow's injects.
type stockBindings struct {
	*anchor.Registry
	workflow []*anchor.Binding
}

func bindings(r *invariants.Run) stockBindings {
	return invariants.FamilyPart(r.Corpus, "anchor bindings", func() (stockBindings, error) {
		var out stockBindings
		var err error
		out.Registry, err = anchor.LoadRegistryFromConfigRoot()
		if err != nil {
			return out, err
		}
		packs, err := extpacks.DiscoverStock()
		if err != nil {
			return out, err
		}
		roots := extpacks.KindDirs(packs, "workflows")
		if len(roots) == 0 {
			return out, fmt.Errorf("no stock workflow directories")
		}
		manifests := 0
		for _, root := range roots {
			err := root.Walk(func(at extpacks.Source, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || d.Name() != "workflow.yaml" {
					return err
				}
				manifests++
				raw, err := at.Read()
				if err != nil {
					return err
				}
				var doc struct {
					ID      string `yaml:"id"`
					Injects []struct {
						On       string          `yaml:"on"`
						Selector anchor.Selector `yaml:"selector"`
						Effect   string          `yaml:"effect"`
						When     string          `yaml:"when"`
						Render   string          `yaml:"render"`
					} `yaml:"injects"`
				}
				if err := yaml.Unmarshal(raw, &doc); err != nil {
					return fmt.Errorf("%s: %w", at, err)
				}
				workflow := strings.TrimSpace(doc.ID)
				for _, inj := range doc.Injects {
					b := &anchor.Binding{
						On: anchor.ID(strings.TrimSpace(inj.On)), Selector: inj.Selector, Effect: strings.TrimSpace(inj.Effect),
						When: strings.TrimSpace(inj.When), Render: strings.TrimSpace(inj.Render), Tier: "workflow",
					}
					if b.Selector.Workflow == nil && workflow != "" {
						b.Selector.Workflow = &workflow
					}
					out.workflow = append(out.workflow, b)
				}
				return nil
			})
			if err != nil {
				return out, err
			}
		}
		if manifests == 0 {
			return out, fmt.Errorf("no workflow.yaml in the stock workflow directories")
		}
		return out, nil
	})
}

var bindingClosure = []invariants.Invariant{{
	Name:    "anchor-bindings-close-over-catalog-and-templates",
	Claim:   "Each anchor binding must identify a declared anchor and any referenced hint or template.",
	Anchors: []invariants.Anchor{invariants.File("lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")},
	Check: func(r *invariants.Run) {
		var doc struct {
			Anchors []struct {
				ID       string    `yaml:"id"`
				Envelope yaml.Node `yaml:"envelope"`
			} `yaml:"anchors"`
		}
		r.Must(yaml.Unmarshal(r.Bytes("lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml"), &doc))
		catalogued := map[string]bool{}
		sites := map[string]snib.InputSite{}
		rows := invariants.YAML(r, anchorCatalog).Child(r, "anchors")
		for i, a := range doc.Anchors {
			if id := strings.TrimSpace(a.ID); id != "" {
				catalogued[id] = true
				sites[id] = snib.InputSite{File: anchorCatalog, Line: rows.Node.Content[i].Line, Key: id}
				if a.Envelope.Kind == 0 {
					r.ReportInput(sites[id], invariants.ID{Call: "check", Finding: "violation", Key: sites[id].Key}, "anchor %s declares no envelope", id)
				}
			}
		}
		r.Expect(len(catalogued), "catalogued anchors")
		reg := bindings(r)
		check := func(b *anchor.Binding, kind string) {
			if b == nil || !b.IsInform() {
				return
			}
			site := sites[string(b.On)]
			if !catalogued[string(b.On)] {
				site = snib.InputSite{File: anchorCatalog, Line: rows.Node.Line, Key: string(b.On)}
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s binding on %s fires on an uncatalogued anchor", kind, b.On)
			}
			if b.Render == "" {
				if kind == "inform" {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "inform binding on %s renders nothing", b.On)
				}
				return
			}
			if b.HintCode != "" {
				if _, ok := reg.HintMessage(b.HintCode); !ok {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s binding on %s references missing or empty hint %s", kind, b.On, b.HintCode)
				}
				return
			}
			if _, err := catalogfixture.StockGuidancePath(b.Render); err != nil {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s binding on %s renders the missing template %s", kind, b.On, b.Render)
			}
		}
		for _, b := range reg.AllInform() {
			check(b, "inform")
		}
		for _, b := range slices.Concat(reg.BindingsOn(anchor.PhaseEntered), reg.workflow) {
			check(b, "workflow")
		}
	},
}, {
	Name:    "guidance-templates-have-inform-bindings",
	Claim:   "Guidance templates require matching inform bindings.",
	Anchors: []invariants.Anchor{invariants.Dir(guidanceDir)},
	Check: func(r *invariants.Run) {
		reg := bindings(r)
		renders := map[string]bool{}
		for _, b := range slices.Concat(reg.AllInform(), reg.BindingsOn(anchor.PhaseEntered), reg.workflow) {
			if b != nil && b.Render != "" && b.HintCode == "" {
				renders[b.Render] = true
			}
		}
		for _, rel := range r.Glob(guidanceDir + "/*.md") {
			stem := strings.TrimSuffix(rel[strings.LastIndex(rel, "/")+1:], ".md")
			if !renders[stem] {
				r.ReportInput(snib.InputSite{File: rel, Key: stem}, invariants.ID{Call: "check", Finding: "violation", Key: stem}, "%s has no inform binding that renders it", rel)
			}
		}
	},
}}
