package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Every tool the catalog declares with save_as runs only when its result can be
// saved and has not been saved before, and then finds its destination ready.
// The handlers know nothing of these steps.
func TestDeclaredSaveAsToolsRunOnceWithAReadyDestination(t *testing.T) {
	bundled, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load tool catalog", err)
	const result = `{"ok":true}`
	declared := 0
	for name, entry := range bundled.Tools {
		if !entry.SaveAs {
			continue
		}
		declared++
		t.Run(name, func(t *testing.T) {
			var destinations []string
			reg := NewDefaultRegistry()
			testutil.FailErr(t, "register", reg.Register(name, func(ctx context.Context, _ map[string]any, tc ToolContext) (string, error) {
				destinations = append(destinations, tc.Execution.SaveAs)
				if tc.Execution.SaveAs == "" {
					return result, nil
				}
				return PublishSingleJSONResponse(ctx, tc, tc.Execution.SaveAs, result, scratchexport.OriginInput{Custody: scratchexport.CustodyLocal, SourceTool: name}, nil, SingleJSONExportFacts{})
			}))
			scratchDir, metaDir := t.TempDir(), t.TempDir()
			var permission error
			call := func(id string, args map[string]any) (string, error) {
				return reg.Run(t.Context(), name, args, ToolContext{
					Invocation: Invocation{ID: id},
					Identity:   InvocationIdentity{SessionID: "session"},
					Execution:  InvocationExecution{SaveAs: "left-over.json"},
					Host: InvocationHost{
						SessionScratchDir:           scratchDir,
						SessionScratchExportMetaDir: metaDir,
						ScratchExport: scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), scratchexport.FileOutcomes{
							MetaRoot: func(context.Context, string) (string, error) { return metaDir, nil },
						}),
						AuthorizeScratchWrite: func(context.Context, scratch.Destination) error { return permission },
					},
				})
			}
			save := map[string]any{scratchexport.SaveAsArgName: "$scratch/out.json"}
			for _, refused := range []struct {
				permission error
				args       map[string]any
				want       policycode.Code
			}{
				{args: map[string]any{scratchexport.SaveAsArgName: "../out.json"}, want: policycode.ScratchExportInvalidDestination},
				{args: map[string]any{scratchexport.SaveAsArgName: 7}, want: policycode.ScratchExportInvalidDestination},
				{args: save, permission: scratchexport.ErrWriteNotAuthorized, want: policycode.ScratchExportWriteDenied},
				{args: save, permission: errors.New("database unavailable"), want: policycode.ScratchExportFailed},
			} {
				permission = refused.permission
				_, err := call("refused", refused.args)
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != refused.want || !reject.BeforeEffect {
					t.Fatalf("%v with permission %v: %v, want %s", refused.args, permission, err, refused.want)
				}
			}
			if len(destinations) != 0 {
				t.Fatalf("a refused call ran its tool %d times", len(destinations))
			}
			permission = nil
			first, err := call("saved", save)
			testutil.FailErr(t, "save", err)
			testutil.FailErr(t, "remove the saved file", os.Remove(filepath.Join(scratchDir, "out.json")))
			again, err := call("saved", save)
			testutil.FailErr(t, "repeat the call", err)
			if again != first {
				t.Fatalf("the repeated call replied %s, want %s", again, first)
			}
			plain, err := call("plain", map[string]any{})
			testutil.FailErr(t, "call without save_as", err)
			if plain != result {
				t.Fatalf("reply without save_as = %s", plain)
			}
			if len(destinations) != 2 || destinations[0] != "out.json" || destinations[1] != "" {
				t.Fatalf("the tool ran with destinations %q, want one save and one plain call", destinations)
			}
		})
	}
	if declared == 0 {
		t.Fatal("the catalog declares no save_as tool")
	}
}
