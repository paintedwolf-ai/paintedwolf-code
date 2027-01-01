package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestProjectViewNeverObservesRollbackTransient pauses a project overlay write
// inside Validate, after Apply put a transient row on disk, and starts a
// projectView read. The read must join the writer's transaction lock and never
// observe the row the rollback removes.
func TestProjectViewNeverObservesRollbackTransient(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.DistroMCP: "providers:\n  - id: p1\n    url: \"https://example.invalid/mcp\"\n    enabled: false\n",
	})

	statePath := t.TempDir()
	projectDir := t.TempDir()

	r, err := NewRuntime(RuntimeOptions{
		StatePath:          statePath,
		GlobalOverridePath: t.TempDir() + "/mcp.yaml",
		Connector:          catalogConnector{},
	})
	testutil.FailErr(t, "NewRuntime", err)
	t.Cleanup(func() { _ = r.Close(t.Context()) })
	r.Catalog.SetProjectOverlayGate(func(context.Context, string) bool { return true })
	testutil.FailErr(t, "load", r.Catalog.Load(context.Background()))

	validateEntered := make(chan struct{})
	proceedValidate := make(chan struct{})
	readerAboutToRead := make(chan struct{})
	readerResult := make(chan projectCatalogView, 1)
	writeDone := make(chan error, 1)

	go func() {
		writeDone <- r.Administration.updateOverlay(context.Background(), projectDir,
			func(_ context.Context, path fseffect.Location) error {
				// The transient row an aborted transaction must never leak to a reader.
				return saveUserMCPConfig(path, UserMCPConfig{Providers: []MCPProviderOverlay{
					{ID: "p1", Enabled: boolPtr(true)},
				}})
			},
			func(context.Context) error {
				close(validateEntered)
				<-proceedValidate
				return errors.New("induced validation failure")
			},
			nil,
			nil,
		)
	}()

	<-validateEntered // Apply succeeded; the transient row is on disk, lock held.

	go func() {
		close(readerAboutToRead)
		readerResult <- r.Catalog.projectView(context.Background(), projectDir)
	}()
	<-readerAboutToRead
	select {
	case view := <-readerResult:
		close(proceedValidate)
		t.Fatalf("projectView returned before writer released lock (view=%+v)", view)
	case <-time.After(50 * time.Millisecond):
	}

	close(proceedValidate) // Let Validate fail and the write roll back.

	if err := <-writeDone; err == nil {
		t.Fatal("expected the induced validation failure to surface")
	}
	view := <-readerResult
	entry, ok := view.entry("p1")
	if !ok {
		t.Fatal("p1 missing from the project view")
	}
	if entry.Enabled {
		t.Fatal("projectView observed the transient enabled=true row the rollback reverted")
	}
}

func boolPtr(b bool) *bool { return &b }

func TestProjectOverlayReadsStayRootedInsideAndOutsideTransaction(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.DistroMCP: "providers: []\n"})
	r, err := NewRuntime(RuntimeOptions{StatePath: t.TempDir(), GlobalOverridePath: filepath.Join(t.TempDir(), "mcp.yaml"), Connector: catalogConnector{}})
	testutil.FailErr(t, "create runtime", err)
	t.Cleanup(func() { _ = r.Close(t.Context()) })
	r.Catalog.SetProjectOverlayGate(func(context.Context, string) bool { return true })
	testutil.FailErr(t, "load", r.Catalog.Load(t.Context()))
	project, outside := t.TempDir(), t.TempDir()
	foreign := filepath.Join(outside, settingsoverlay.BasenameMCP)
	const body = "providers: []\n"
	testutil.FailErr(t, "write outside overlay", os.WriteFile(foreign, []byte(body), 0o600))
	testutil.FailErr(t, "link folder", os.Symlink(outside, settingsoverlay.Dir(project)))
	held, _ := withOverlayLockHeld(t.Context(), projectMCPPath(project))
	for _, ctx := range []context.Context{t.Context(), held} {
		view := r.Catalog.projectView(ctx, project)
		if !view.applies || len(view.rejected) != 1 || view.rejected[0].Layer != CatalogLayerProject {
			t.Fatalf("unavailable project overlay did not stop the merge: %+v", view.rejected)
		}
	}
	applied := false
	err = r.Administration.updateOverlay(t.Context(), project, func(context.Context, fseffect.Location) error {
		applied = true
		return nil
	}, nil, nil, nil)
	if err == nil || applied {
		t.Fatalf("outside snapshot reached apply=%t, error=%v", applied, err)
	}
	got, err := os.ReadFile(foreign)
	testutil.FailErr(t, "outside overlay", err)
	if string(got) != body {
		t.Fatal("outside overlay was modified")
	}
}
