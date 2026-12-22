package profiles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubRecordsWorkspace struct {
	roots []string
}

func (s stubRecordsWorkspace) SettingsRoots(context.Context, *api.Session) []string { return s.roots }
func (s stubRecordsWorkspace) Applies(context.Context, string, *api.Session) bool   { return true }
func (s stubRecordsWorkspace) ProjectForSession(context.Context, *api.Session) *project.Project {
	return nil
}

func writeRecordsOverlayFile(t *testing.T, projectDir, body string) {
	t.Helper()
	dir := settingsoverlay.Dir(projectDir)
	testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "write records-overlay.yaml",
		os.WriteFile(filepath.Join(dir, settingsoverlay.BasenameRecordsOverlay), []byte(body), 0o644))
}

func TestProjectLoaderRecordsOverlayPersistenceAndFrozenLiveIntersection(t *testing.T) {
	t.Parallel()

	bundled, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	sess := &api.Session{ID: "sess-overlay-1", Posture: "default"}
	workerTopo := recordrelations.Topology{
		SessionID: "sess-overlay-1",
		WorkerID:  "w1",
		LegID:     "leg-1",
		IsWorker:  true,
	}

	t.Run("omitted_overlay_preserves_shipped_grants", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		svc := &Service{workspace: stubRecordsWorkspace{roots: []string{dir}}}
		out := svc.ConstrainSessionProfiles(context.Background(), sess, bundled)
		b := sandbox.NewBoundary(sandbox.Config{}, out)
		reach, ok := b.RecordsReach(context.Background(), sess.ID, "implement", nil, nil, workerTopo)
		if !ok || !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
			t.Fatalf("omitted overlay reach = %+v, want shared_findings.insert allowed", reach)
		}
	})

	t.Run("empty_record_writes_survives_frozen_live_intersection", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeRecordsOverlayFile(t, dir, "record_writes: []\n")
		svc := &Service{workspace: stubRecordsWorkspace{roots: []string{dir}}}
		narrowed := svc.ConstrainSessionProfiles(context.Background(), sess, bundled)

		b := sandbox.NewBoundary(sandbox.Config{}, narrowed)
		ctx := sandbox.WithSessionID(context.Background(), sess.ID)
		frozenCtx, err := b.WithToolProfileSnapshot(ctx, "implement")
		testutil.FailErr(t, "WithToolProfileSnapshot", err)

		// Even if live project overlay is removed later, frozen empty grant still denies writes.
		b.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return bundled })
		reach, ok := b.RecordsReach(frozenCtx, sess.ID, "implement", nil, nil, workerTopo)
		if !ok {
			t.Fatal("RecordsReach returned !ok")
		}
		for _, k := range recordrelations.Kinds {
			if reach.AllowedWriteKind(k) {
				t.Fatalf("frozen empty record_writes allowed %s after live widening", k)
			}
		}
	})

	t.Run("glob_selector_narrows_matching_catalog_operation_only", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeRecordsOverlayFile(t, dir, "deny_tools:\n  - record_*\n")
		svc := &Service{workspace: stubRecordsWorkspace{roots: []string{dir}}}
		narrowed := svc.ConstrainSessionProfiles(context.Background(), sess, bundled)

		b := sandbox.NewBoundary(sandbox.Config{}, narrowed)
		reach, ok := b.RecordsReach(context.Background(), sess.ID, "implement", nil, nil, workerTopo)
		if !ok {
			t.Fatal("RecordsReach returned !ok")
		}
		if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
			t.Fatal("record_* glob overlay must deny shared_findings.insert")
		}
		if !reach.AllowedWriteKind(recordrelations.SessionKind) || !reach.AllowedWriteKind(recordrelations.CoordinationKind) {
			t.Fatalf("record_* glob overlay should keep kind ceilings: %+v", reach)
		}
	})

	t.Run("unrelated_live_denial_preserves_record_writes", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeRecordsOverlayFile(t, dir, "deny_tools:\n  - web_search\n")
		svc := &Service{workspace: stubRecordsWorkspace{roots: []string{dir}}}
		narrowed := svc.ConstrainSessionProfiles(context.Background(), sess, bundled)

		var impl sandbox.ToolProfile
		for _, p := range narrowed {
			if p.ID == "implement" {
				impl = p
				break
			}
		}
		if !slices.Contains(impl.DenyTools, "web_search") {
			t.Fatalf("unrelated live denial web_search was dropped from DenyTools: %v", impl.DenyTools)
		}
		b := sandbox.NewBoundary(sandbox.Config{}, narrowed)
		reach, ok := b.RecordsReach(context.Background(), sess.ID, "implement", nil, nil, workerTopo)
		if !ok || !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
			t.Fatalf("unrelated denial web_search unexpectedly narrowed shared_findings.insert: %+v", reach)
		}
	})

	t.Run("unknown_selector_rejected_and_fails_closed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeRecordsOverlayFile(t, dir, "deny_tools:\n  - completely_unknown_tool_xyz\n")

		_, err := ApplyProjectRecordsOverlays(bundled, []string{dir})
		var transErr *sandbox.OverlayTranslationError
		if !errors.As(err, &transErr) || transErr.Reason != sandbox.OverlayErrUnknownSelector {
			t.Fatalf("ApplyProjectRecordsOverlays unknown selector err = %v, want *OverlayTranslationError(%s)", err, sandbox.OverlayErrUnknownSelector)
		}

		// ConstrainSessionProfiles fails closed on invalid overlay (revokes all writes).
		svc := &Service{workspace: stubRecordsWorkspace{roots: []string{dir}}}
		failedClosed := svc.ConstrainSessionProfiles(context.Background(), sess, bundled)
		b := sandbox.NewBoundary(sandbox.Config{}, failedClosed)
		reach, ok := b.RecordsReach(context.Background(), sess.ID, "implement", nil, nil, workerTopo)
		if !ok {
			t.Fatal("RecordsReach returned !ok")
		}
		if reach.AllowedWriteKind(recordrelations.SessionKind) || reach.AllowedWriteKind(recordrelations.CoordinationKind) {
			t.Fatalf("invalid overlay did not fail closed on record writes: %+v", reach)
		}
	})

	_ = projectcontrib.SurfaceProjectSettings
}
