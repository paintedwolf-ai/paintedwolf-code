package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestSaveAsSafeDiagnosticsOmitPrivateHostRootSentinel(t *testing.T) {
	t.Parallel()
	const privateSentinel = "/private/host-root-sentinel-xyz/session-99/scratch"
	wrappedFS := &os.PathError{
		Op:   "openat",
		Path: privateSentinel + "/sub/out.json",
		Err:  os.ErrExist,
	}

	// 1. Pre-execution rejection via MapSaveAsReject omits raw host paths and
	// does not reflect invalid rawDest inputs; marks BeforeEffect=true.
	for _, tc := range []struct {
		name    string
		rawDest string
		err     error
		want    string
	}{
		{
			name:    "wrapped destination exists",
			rawDest: "sub/out.json",
			err:     fmt.Errorf("%w: %w", scratchexport.ErrDestinationExists, wrappedFS),
			want:    "$scratch/sub/out.json",
		},
		{
			name:    "invalid raw traversal with sentinel",
			rawDest: "../host-root-sentinel-xyz/escape.json",
			err:     fmt.Errorf("%w: %w", scratchexport.ErrInvalidDestination, wrappedFS),
			want:    "$scratch/<invalid>",
		},
		{
			name:    "unexpected wrapped os.PathError",
			rawDest: privateSentinel + "/abs.json",
			err:     wrappedFS,
			want:    "$scratch/<invalid>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mapped := tools.MapSaveAsReject(tc.rawDest, tc.err)
			rej := toolrejection.AsToolReject(mapped)
			if rej == nil || !rej.BeforeEffect {
				t.Fatalf("expected BeforeEffect ToolReject, got %#v", mapped)
			}
			if gotPath, _ := rej.Data["path"].(string); gotPath != tc.want {
				t.Fatalf("reject path = %q, want %q", gotPath, tc.want)
			}
			rawJSON, err := json.Marshal(rej.Data)
			if err != nil {
				t.Fatalf("marshal reject data: %v", err)
			}
			if strings.Contains(string(rawJSON), "host-root-sentinel-xyz") {
				t.Fatalf("pre-execution reject leaked private sentinel: %s", string(rawJSON))
			}
		})
	}

	// 2. Post-operation AttachExportFailure omits private host sentinel and
	// never reflects invalid rawDest inputs, while marking operation_completed=true
	// and rerun_operation=false.
	attached := scratchexport.AttachExportFailure(
		`{"ok":true}`,
		"../host-root-sentinel-xyz/escape.json",
		fmt.Errorf("%w: %w", scratchexport.ErrParentMissing, wrappedFS),
	)
	if strings.Contains(attached, "host-root-sentinel-xyz") {
		t.Fatalf("AttachExportFailure leaked private sentinel: %s", attached)
	}
	var env struct {
		ExportError struct {
			Path               string `json:"path"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
		} `json:"export_error"`
	}
	if err := json.Unmarshal([]byte(attached), &env); err != nil {
		t.Fatalf("unmarshal AttachExportFailure: %v", err)
	}
	if env.ExportError.Path != "$scratch/<invalid>" || !env.ExportError.OperationCompleted || env.ExportError.RerunOperation {
		t.Fatalf("unexpected AttachExportFailure payload: %+v", env.ExportError)
	}
}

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
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register", reg.Register(name, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				destinations = append(destinations, tc.Execution.SaveAs)
				if tc.Execution.SaveAs == "" {
					return result, nil
				}
				return tools.PublishSingleJSONResponse(ctx, tc, tc.Execution.SaveAs, result, scratchexport.OriginInput{Custody: scratchexport.CustodyLocal, SourceTool: name}, nil, tools.SingleJSONExportFacts{})
			}))
			scratchDir, metaDir := t.TempDir(), t.TempDir()
			var permission error
			call := func(id string, args map[string]any) (string, error) {
				return reg.Run(t.Context(), name, args, tools.ToolContext{
					Invocation: tools.Invocation{ID: id},
					Identity:   tools.InvocationIdentity{SessionID: "session"},
					Execution:  tools.InvocationExecution{SaveAs: "left-over.json"},
					Host: tools.InvocationHost{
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
