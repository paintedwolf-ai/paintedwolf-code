package tools_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
			want:    "@scratch/sub/out.json",
		},
		{
			name:    "invalid raw traversal with sentinel",
			rawDest: "../host-root-sentinel-xyz/escape.json",
			err:     fmt.Errorf("%w: %w", scratchexport.ErrInvalidDestination, wrappedFS),
			want:    "@scratch/<invalid>",
		},
		{
			name:    "unexpected wrapped os.PathError",
			rawDest: privateSentinel + "/abs.json",
			err:     wrappedFS,
			want:    "@scratch/<invalid>",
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
	if env.ExportError.Path != "@scratch/<invalid>" || !env.ExportError.OperationCompleted || env.ExportError.RerunOperation {
		t.Fatalf("unexpected AttachExportFailure payload: %+v", env.ExportError)
	}
}
