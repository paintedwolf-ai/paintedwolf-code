package releasecontract

import (
	"fmt"
	"go/parser"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint/hintsites"
	"github.com/lycaon/lycaon/internal/oarcore"
	"gopkg.in/yaml.v3"
)

// Inspect the candidate checkout, including uncommitted changes. Neither
// the checker binary's embedded config nor a baseline's producers can
// establish that a public hint is still emitted by the candidate.
func checkHintProducers(candidate releaseSource, codes map[string]codeSignature) error {
	var banners []string
	for code, sig := range codes {
		if strings.TrimSpace(sig.Emit) == "banner" {
			banners = append(banners, code)
		}
	}
	paths, err := candidate.paths(packsRoot)
	if err != nil {
		return err
	}
	guards, err := requiredRejections(candidate, paths, codes)
	if err != nil {
		return err
	}
	if len(banners) == 0 && len(guards) == 0 {
		return nil
	}
	inventory := hintsites.New()
	if len(guards) > 0 {
		inventory.TrackRejections()
	}
	files, err := candidate.paths("lycaon/internal")
	if err != nil {
		return err
	}
	for _, rel := range files {
		name := strings.TrimPrefix(rel, "lycaon/")
		if !hintsites.Production(name) {
			continue
		}
		raw, err := candidate.show(rel)
		if err != nil {
			return fmt.Errorf("read hint producer %s: %w", rel, err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, raw, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse hint producer %s: %w", rel, err)
		}
		inventory.File(name, file)
	}
	for _, rel := range paths {
		if !strings.Contains(rel, "/guidance/") || !strings.HasSuffix(rel, ".md") {
			continue
		}
		raw, err := candidate.show(rel)
		if err != nil {
			return fmt.Errorf("read banner template %s: %w", rel, err)
		}
		inventory.Template(strings.TrimPrefix(rel, packsRoot+"/"), raw)
	}
	if missing := inventory.Missing(banners); len(missing) > 0 {
		return fmt.Errorf("banner hints have no production emission site: %s", strings.Join(missing, ", "))
	}
	if len(guards) > 0 {
		if missing := inventory.MissingRejections(guards); len(missing) > 0 {
			return fmt.Errorf("self-keyed rejection guards have no production code source: %s", strings.Join(missing, ", "))
		}
	}
	return nil
}

// A rule triggered by another observation may mint its own decision code.
// Only rules requiring their own incoming rejection need an upstream source.
func requiredRejections(candidate releaseSource, paths []string, codes map[string]codeSignature) ([]string, error) {
	var out []string
	for _, rel := range paths {
		if !strings.Contains(rel, "/policy/") || !strings.HasSuffix(rel, ".yaml") {
			continue
		}
		raw, err := candidate.show(rel)
		if err != nil {
			return nil, err
		}
		var rule struct {
			ID   string
			On   string
			When string
		}
		if err := yaml.Unmarshal(raw, &rule); err != nil {
			return nil, fmt.Errorf("read policy %s: %w", rel, err)
		}
		if rule.On != "tool.rejected" || !strings.HasPrefix(codes[rule.ID].Emit, "guard:") {
			continue
		}
		requires, err := oarcore.RequiresFactString(rule.When, "paintedwolf.rejection_code", rule.ID)
		if err != nil {
			return nil, fmt.Errorf("parse policy %s: %w", rel, err)
		}
		if requires {
			out = append(out, rule.ID)
		}
	}
	return out, nil
}
