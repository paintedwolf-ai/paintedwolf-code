package invariants

import (
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hintregistry"
)

// GuidanceEmission is the inventory of agent-feedback emission sites in
// production Go. Hint references use module-relative file and line.
type GuidanceEmission struct {
	// HintCodeRefs maps a registered hint code to string literals naming it
	// in internal/.
	HintCodeRefs map[string][]string
	// QueuePendingTextSites are calls of QueuePendingText.
	QueuePendingTextSites []token.Pos
	// InlineCodeNudgeLiterals are "Code: FOO — …" literals in coordinator packages.
	InlineCodeNudgeLiterals []token.Pos
}

// HasEmissionSite reports whether production code names code.
func (s *GuidanceEmission) HasEmissionSite(code string) bool {
	return len(s.HintCodeRefs[code]) > 0
}

// GuidanceEmissionOf returns the emission inventory, built once per corpus.
func GuidanceEmissionOf(r *Run) *GuidanceEmission {
	g := r.Go()
	cfg := HintConfig(r.Corpus)
	queuePendingText := Identity{
		Pkg:  "github.com/lycaon/lycaon/internal/coordinator/kick",
		Recv: "KickEngine",
		Name: "QueuePendingText",
	}
	return RunPart(r, "guidance emission", func(r *Run) (*GuidanceEmission, error) {
		out := &GuidanceEmission{HintCodeRefs: map[string][]string{}}
		for _, f := range g.Files() {
			if f.IsTest {
				continue
			}
			site := func(pos token.Pos) string { return fmt.Sprintf("%s:%d", f.Rel, g.Line(pos)) }
			r.RefsTo(f, f.Syntax(), func(ref Reference) {
				out.QueuePendingTextSites = append(out.QueuePendingTextSites, ref.Pos)
			}, queuePendingText)
			StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if Under(f, "internal/session", "internal/delegation", "internal/coordinator") &&
					strings.Contains(value, "Code:") && (strings.Contains(value, "—") || strings.Contains(value, " - ")) {
					out.InlineCodeNudgeLiterals = append(out.InlineCodeNudgeLiterals, lit.Pos())
				}
				if _, registered := cfg.HintCodes[value]; registered && Under(f, "internal") {
					out.HintCodeRefs[value] = appendUnique(out.HintCodeRefs[value], site(lit.Pos()))
				}
			})
		}
		return out, nil
	})
}

func appendUnique(items []string, item string) []string {
	if slices.Contains(items, item) {
		return items
	}
	return append(items, item)
}

type hintRegistry struct {
	cfg   guidance.HintConfig
	files map[string]string
}

// HintConfig reads policy from this checkout, preserving the loader's
// document identity (which need not be the filename).
func HintConfig(c *Corpus) *guidance.HintConfig {
	return &hints(c).cfg
}

func HintSite(r *Run, code string) snib.InputSite {
	file := hints(r.Corpus).files[code]
	return snib.InputSite{File: file, Line: YAML(r, file).Node.Line, Key: code}
}

func hints(c *Corpus) *hintRegistry {
	return Part(c, "hint registry", func() (*hintRegistry, error) {
		out := &hintRegistry{files: map[string]string{}}
		out.cfg.HintCodes = map[string]guidance.HintEntry{}
		for _, dir := range c.Glob("lycaon/config/packs/painted-wolf/*/policy") {
			entries, err := hintregistry.List(extpacks.OnDisk(c.Path(dir)))
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if old := out.files[e.Code]; old != "" {
					return nil, fmt.Errorf("duplicate hint %s in %s and %s", e.Code, old, e.Path)
				}
				var row guidance.HintEntry
				if err := config.DecodeYAML(e.Body, &row); err != nil {
					return nil, fmt.Errorf("%s: %w", e.Path, err)
				}
				out.cfg.HintCodes[e.Code] = row
				out.files[e.Code] = dir + "/" + filepath.Base(e.Path.String())
			}
		}
		return out, nil
	})
}
