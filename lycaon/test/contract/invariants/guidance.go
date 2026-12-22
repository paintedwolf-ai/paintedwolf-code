package invariants

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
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

// HintConfig returns the stock hint registry, loaded once.
func HintConfig(c *Corpus) *guidance.HintConfig {
	return Part(c, "hint registry", func() (*guidance.HintConfig, error) {
		cfg, err := guidance.LoadHintConfigStock()
		if err == nil && len(cfg.HintCodes) == 0 {
			err = fmt.Errorf("the hint registry is empty")
		}
		return cfg, err
	})
}
