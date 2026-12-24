package native

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// holdingJournal counts the effects that still hold a file.
type holdingJournal struct {
	sourceeffect.Journal
	prepared, held int
}

type holdingEffect struct {
	journal *holdingJournal
	count   int
	ended   bool
}

func (j *holdingJournal) hold(count int) *holdingEffect {
	j.prepared++
	j.held++
	return &holdingEffect{journal: j, count: count}
}

func (j *holdingJournal) PrepareEffect(context.Context, sourceeffect.Plan) (sourceeffect.Pending, error) {
	return j.hold(1), nil
}

func (j *holdingJournal) PrepareEffects(_ context.Context, _ sourceeffect.Memory, plans []sourceeffect.Plan) (sourceeffect.PendingEffects, error) {
	return j.hold(len(plans)), nil
}

func (*holdingEffect) ID() string      { return "effect" }
func (e *holdingEffect) IDs() []string { return make([]string, e.count) }
func (e *holdingEffect) Close() {
	if !e.ended {
		e.ended = true
		e.journal.held--
	}
}
func (e *holdingEffect) Finish(_ context.Context, err error) error               { e.Close(); return err }
func (e *holdingEffect) Record(context.Context, []sourceeffect.Completion) error { return nil }

// A change that panics after it took hold of its file lets go of it, or every
// later change of that file would wait for nobody.
func TestAStoppedChangeLetsGoOfItsFile(t *testing.T) {
	stage := func(ctx context.Context, tc tools.ToolContext, root, name string) *agentStreamStage {
		stage, _, err := stageAgentStream(ctx, tc, agentStreamRequest{
			Target: testMutationTarget(filepath.Join(root, name)), Source: strings.NewReader("text"), KnownAbsent: true})
		testutil.FailErr(t, "stage "+name, err)
		return stage
	}
	for name, change := range map[string]func(context.Context, tools.ToolContext, string) error{
		"file": func(ctx context.Context, tc tools.ToolContext, root string) error {
			return applyAgentFile(ctx, tc, testMutationTarget(filepath.Join(root, "new.txt")), []byte("text"), nil, "")
		},
		"stream": func(ctx context.Context, tc tools.ToolContext, root string) error {
			stage := stage(ctx, tc, root, "new.txt")
			defer stage.Close()
			_, err := stage.Commit(ctx, tc)
			return err
		},
		"batch": func(ctx context.Context, tc tools.ToolContext, root string) error {
			stages := []*agentStreamStage{stage(ctx, tc, root, "one.txt"), stage(ctx, tc, root, "two.txt")}
			defer stages[0].Close()
			defer stages[1].Close()
			_, _, err := publishAgentStreams(ctx, tc, nil, stages)
			return err
		},
		"folder": func(ctx context.Context, tc tools.ToolContext, root string) error {
			_, err := mkdirAgentPath(ctx, tc, testMutationTarget(filepath.Join(root, "folder")), 0o755)
			return err
		},
		"permissions": func(ctx context.Context, tc tools.ToolContext, root string) error {
			return chmodAgentPath(ctx, tc, testMutationTarget(filepath.Join(root, "old.txt")), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "write the file", os.WriteFile(filepath.Join(root, "old.txt"), []byte("text"), 0o644))
			journal := &holdingJournal{}
			ctx := tools.WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error {
				if journal.prepared > 0 {
					panic("stopped")
				}
				return nil
			})
			tc := nativefixture.Context(root)
			tc.Identity.ProjectID = "p1"
			tc.Source.SourceMutations = journal
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("the change did not stop")
					}
				}()
				_ = change(ctx, tc, root)
			}()
			if journal.prepared == 0 || journal.held != 0 {
				t.Fatalf("%d of %d changes still hold their file", journal.held, journal.prepared)
			}
		})
	}
}
