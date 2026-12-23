package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type noopTurnSurface struct{}

func (noopTurnSurface) PromptTurnSurfaceID(string) string { return "" }

// The stock rules turn what a real command read into one note about its folder,
// and into none for the next read there.
func TestCommandReadGivesOneNoteAboutItsFolder(t *testing.T) {
	f, _, proj := documentProgram(t)
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(f.Dir, "pkg"), 0o755))
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.Dir, "pkg", "target.go"), []byte("package pkg\n\nfunc Alpha() int {\n\treturn 1\n}\n"), 0o600))
	testutil.FailErr(t, "write guide", os.WriteFile(filepath.Join(f.Dir, "README.md"), []byte("# repo guide\n"), 0o600))
	prepare := f.Context
	var out *tools.ToolInvocationOut
	f.Context = func(dir string, tc *tools.ToolContext) {
		if prepare != nil {
			prepare(dir, tc)
		}
		out = &tools.ToolInvocationOut{}
		tc.Effects.Out = out
	}

	schemas := filepath.Join(filepath.Dir(configlayout.FindModuleRoot()), "schemas")
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install engine declaration", oar.InstallEngineDeclarationBundled(schemas))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load feedback text", err)
	loader, err := oar.NewLoader(schemas)
	testutil.FailErr(t, "open rule loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock rules", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolPost)
	feedback := policyfeedback.New()
	feedback.SetRenderer(oar.NewRenderer(guidance.NewStaticRejectFormatter(hints), nil))
	feedback.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		ScreenText: func(_ context.Context, _, text string) (string, error) { return text, nil },
	})
	notes := policyfacts.New(nil)
	notes.SetPipeline(pipeline)
	notes.SetSources(nil, nil, nil, feedback, nil)
	notes.SetSurface(noopTurnSurface{})
	notes.SetSourceNav(sourcenav.NewService())

	sess := &api.Session{ID: f.Session, ProjectID: proj.ID}
	const cmd = "cat pkg/target.go"
	for _, turn := range []string{"first", "second"} {
		raw, err := f.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "run command", err)
		ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
			SessionID: sess.ID, ProjectID: proj.ID, TurnID: turn, CallerID: sess.ID, OccurrenceKey: turn,
			SessionOutputDir: f.OutputDir, Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		notes.BeginSourceNavTurn(sess.ID, turn)
		delivered, facts := notes.AfterTool(ctx, sess, "command", map[string]any{"command": cmd}, raw, 1, out.Facts)
		if first := turn == "first"; facts.HasCode(policycode.SourceAreaContext) != first || strings.Contains(delivered[len(raw):], "README.md") != first {
			t.Fatalf("%s read: codes %v, delivered %q", turn, facts.Codes, delivered)
		}
	}
}
