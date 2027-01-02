package toolexecution

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// Allow once on a folder read must carry the folder's read authority into the
// call's SessionReadPaths and ApprovedFileAccess so opening a file inside the
// folder succeeds, matching Allow for a day.
func TestReadPathAllowOnceCoversFilesInsideApprovedFolder(t *testing.T) {
	dir := fspath.CanonicalPath(t.TempDir())
	fileInside := filepath.Join(dir, "inside.txt")
	testutil.FailErr(t, "write file inside folder", os.WriteFile(fileInside, []byte("ok"), 0o600))

	e := NewExecutor(nil, nil, "")
	// Single-use "Allow once" installs no session grant, so the session overlay
	// remains empty after AuthorizeRead approves the folder.
	e.Boundary.SetSessionReadPathOverlay(func(context.Context, string, string) []string {
		return nil
	})
	e.Boundary.SetReadPathPreflight(func(_ context.Context, _ string, _ map[string]any, _ tools.ToolContext, path string) (PathPreflightResult, error) {
		return PathPreflightResult{
			Authorized: true,
			FileAccess: []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead, Tree: true}},
		}, nil
	})

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: contract},
	}
	args := map[string]any{
		"command":            "cat " + fileInside,
		"capability_request": map[string]any{"read_paths": []any{dir}},
	}
	_, _, prepared, err := e.ReviewProgramCallCapabilities(t.Context(), "command", "", args, tc)
	testutil.FailErr(t, "prepare invocation with allow-once folder read", err)

	if !slices.Contains(prepared.Files.SessionReadPaths, dir) {
		t.Fatalf("SessionReadPaths = %v, want folder %q included after allow-once", prepared.Files.SessionReadPaths, dir)
	}
	covered := slices.ContainsFunc(prepared.Files.ApprovedFileAccess, func(granted pathgrant.Path) bool {
		return pathgrant.CoversCanonicalTarget(granted, fileInside, pathgrant.AccessRead)
	})
	if !covered {
		t.Fatalf("ApprovedFileAccess = %+v, want folder grant covering %q", prepared.Files.ApprovedFileAccess, fileInside)
	}
}
