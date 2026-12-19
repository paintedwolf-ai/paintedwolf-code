package projectpaths

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type recoveryTestRegistry struct{ inv workspace.Inventory }

func (r recoveryTestRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.inv)
}

func TestDatabaseRecoveryRootsProjection(t *testing.T) {
	ctx := t.Context()
	boundary, err := sandbox.NewBoundary(t.TempDir())
	testutil.FailErr(t, "boundary", err)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "writable",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
		}}
	})

	capture := func(roots []workspace.Root) *workspace.Frame {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		testutil.FailErr(t, "private dir", os.MkdirAll(dir, 0o700))
		d := workspace.NewDirectory(dir, nil)
		t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
		scope := workspace.Scope{Project: "p", Session: "s1", Actor: "agent"}
		frame, err := d.Capture(ctx, recoveryTestRegistry{workspace.Inventory{Scope: scope, Roots: roots}}, scope)
		testutil.FailErr(t, "capture", err)
		return frame
	}

	makeTC := func(frame *workspace.Frame, askMode bool) tools.ToolContext {
		var tc tools.ToolContext
		tc.Identity.SessionID = "s1"
		tc.Identity.PermissionProfile = "writable"
		tc.Source.AskMode = askMode
		tc.Host.Databases = frame
		return tc
	}

	// 1. Visible writable entry returns a one-element Roots list.
	roots := []workspace.Root{{ID: "ro", Label: "records", Variable: "records", Authority: "one", Visible: true, ReadOnly: true}}
	for i := range toolrejection.DatabaseVisibleCap + 2 {
		id := fmt.Sprintf("w%d", i)
		roots = append(roots, workspace.Root{ID: id, Label: id, Variable: id, Authority: "one", Visible: true})
	}
	frame := capture(roots)
	w0, err := frame.Lookup("w0.db")
	testutil.FailErr(t, "lookup w0", err)
	roEntry, err := frame.Lookup("records.db")
	testutil.FailErr(t, "lookup records", err)

	got, ok := DatabaseRecovery(makeTC(frame, false), boundary, &w0, "")(ctx, "s1", "writable")
	if !ok || !got.Save || !got.Writable || !slices.Equal(got.Roots, []string{workspace.QuotedOperand("db", "w0.db")}) || got.RootsMore != 0 {
		t.Fatalf("writable entry: got=%+v ok=%v", got, ok)
	}

	// 2. Read-only entry lists visible writable roots capped at DatabaseVisibleCap with RootsMore.
	got, ok = DatabaseRecovery(makeTC(frame, false), boundary, &roEntry, "")(ctx, "s1", "writable")
	if !ok || !got.Save || got.Writable || len(got.Roots) != toolrejection.DatabaseVisibleCap || got.RootsMore != 2 {
		t.Fatalf("read-only entry with >cap writable roots: got=%+v ok=%v", got, ok)
	}

	// 3. Ask mode (and session mismatch) never exposes writable Roots.
	got, ok = DatabaseRecovery(makeTC(frame, true), boundary, &w0, "")(ctx, "s1", "writable")
	if !ok || got.Save || got.Writable || len(got.Roots) != 0 || got.RootsMore != 0 {
		t.Fatalf("ask mode: got=%+v ok=%v", got, ok)
	}
	if _, ok := DatabaseRecovery(makeTC(frame, false), boundary, &w0, "")(ctx, "other-session", "writable"); ok {
		t.Fatal("mismatched session resolved recovery")
	}

	// 4. Read-only entry with zero writable roots exposes no Roots.
	roOnly := capture([]workspace.Root{{ID: "ro", Label: "records", Variable: "records", Authority: "one", Visible: true, ReadOnly: true}})
	roOnlyEntry, err := roOnly.Lookup("records.db")
	testutil.FailErr(t, "lookup roOnly", err)
	got, ok = DatabaseRecovery(makeTC(roOnly, false), boundary, &roOnlyEntry, "")(ctx, "s1", "writable")
	if !ok || !got.Save || got.Writable || len(got.Roots) != 0 || got.RootsMore != 0 {
		t.Fatalf("read-only only: got=%+v ok=%v", got, ok)
	}
}
