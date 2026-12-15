package releasecontract

import (
	"fmt"
	"go/parser"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint/hintsites"
)

// Inspect the candidate checkout, including uncommitted changes. Neither
// the checker binary's embedded config nor a baseline's producers can
// establish that a public banner is still emitted by the candidate.
func checkBannerProducers(candidate releaseSource, codes map[string]codeSignature) error {
	var banners []string
	for code, sig := range codes {
		if strings.TrimSpace(sig.Emit) == "banner" {
			banners = append(banners, code)
		}
	}
	if len(banners) == 0 {
		return nil
	}
	inventory := hintsites.New()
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
			return fmt.Errorf("read banner producer %s: %w", rel, err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, raw, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse banner producer %s: %w", rel, err)
		}
		inventory.File(name, file)
	}
	paths, err := candidate.paths(packsRoot)
	if err != nil {
		return err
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
	return nil
}
