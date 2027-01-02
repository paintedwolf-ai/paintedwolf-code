package invariants

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
)

// GuidanceEmission is the inventory of agent-feedback emission sites in
// production Go.
type GuidanceEmission struct {
	// QueuePendingGuidanceSites are references to QueuePendingGuidance outside
	// the package that renders registered hints.
	QueuePendingGuidanceSites []token.Pos
	// InlineCodeNudgeLiterals are "Code: FOO — …" literals in coordinator packages.
	InlineCodeNudgeLiterals []token.Pos
}

// GuidanceEmissionOf returns the emission inventory, built once per corpus.
func GuidanceEmissionOf(r *Run) *GuidanceEmission {
	g := r.Go()
	queuePendingGuidance := Identity{
		Pkg:  "github.com/lycaon/lycaon/internal/coordinator/kick",
		Recv: "KickEngine",
		Name: "QueuePendingGuidance",
	}
	return RunPart(r, "guidance emission", func(r *Run) (*GuidanceEmission, error) {
		out := &GuidanceEmission{}
		for _, f := range g.Files() {
			if f.IsTest {
				continue
			}
			if !Under(f, "internal/session/guidancedelivery") {
				r.RefsTo(f, f.Syntax(), func(ref Reference) {
					out.QueuePendingGuidanceSites = append(out.QueuePendingGuidanceSites, ref.Pos)
				}, queuePendingGuidance)
			}
			StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if Under(f, "internal/session", "internal/coordinator") &&
					strings.Contains(value, "Code:") && (strings.Contains(value, "—") || strings.Contains(value, " - ")) {
					out.InlineCodeNudgeLiterals = append(out.InlineCodeNudgeLiterals, lit.Pos())
				}
			})
		}
		return out, nil
	})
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
		for _, file := range c.Glob("lycaon/config/packs/painted-wolf/*/policy/*.yaml") {
			body, err := extpacks.NormalizePolicyDocument(config.ExpandOverlayDir(c.Bytes(file)))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			code, _, declared, err := extpacks.PolicyDocumentIdentity(body)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if !declared {
				code = strings.TrimSuffix(path.Base(file), ".yaml")
			}
			if old := out.files[code]; old != "" {
				return nil, fmt.Errorf("duplicate hint %s in %s and %s", code, old, file)
			}
			var row guidance.HintEntry
			if err := config.DecodeYAML(body, &row); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			out.cfg.HintCodes[code] = row
			out.files[code] = file
		}
		return out, nil
	})
}
