package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type captureLandingRefs struct {
	held []editordoc.PathRef
}

func (c *captureLandingRefs) HoldPromotedDocuments(_ context.Context, _ *project.Project, refs []editordoc.PathRef) (editordoc.PromotedDocumentHold, error) {
	c.held = append(c.held, refs...)
	return nil, nil
}

func TestPromoteFolderNamedLikeRoot(t *testing.T) {
	for _, mode := range []string{"both", "literal", "drop"} {
		t.Run(mode, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "root")
			testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(source, "@root"), 0o755))
			all := []string{"a", "@root/a"}
			write := func(dir, name, body string) {
				t.Helper()
				testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
			}
			for _, name := range all {
				write(source, name, "original "+name)
			}
			edit := all
			if mode == "literal" {
				edit = all[1:]
			}
			want := map[sourcefeed.Address]string{}
			service, id := completedWorkerResult(t, source, func(branch string) {
				for _, name := range edit {
					write(branch, name, "changed "+name)
					if mode != "drop" || name == "a" {
						want[sourcefeed.Address{RootID: "root", Path: name}] = "changed " + name
					}
				}
			})
			task, ok := service.Queue.Get(id)
			if !ok {
				t.Fatal("missing completed task")
			}
			roots := service.taskRootRefs(t.Context(), task)
			if len(roots) != 1 || roots[0].Label != "root" {
				t.Fatalf("unexpected roots %+v", roots)
			}
			doc := &captureLandingRefs{}
			service.Documents = doc
			var changed []sourcefeed.Address
			t.Cleanup(sourcefeed.Subscribe(testdbseed.DefaultProjectID, sourceworkspace.ID(testdbseed.DefaultProjectID, roots), func(n sourcefeed.Notice) {
				changed = append(changed, n.Changed...)
			}))
			const displayed = "./@root/a"
			preview, err := service.PreviewForSession(t.Context(), "parent", id, "full", parseOverlayPathFilter(displayed))
			testutil.FailErr(t, "preview", err)
			if len(preview.Paths) != 1 || preview.Paths[0] != displayed || len(preview.CleanPaths) != 1 || preview.CleanPaths[0] != displayed {
				t.Errorf("selected paths %q, clean %q", preview.Paths, preview.CleanPaths)
			}
			var in api.PromoteOverlayInput
			if mode == "drop" {
				in.Resolutions = parsePromoteResolutions([]any{map[string]any{"path": displayed, "action": string(api.WorkerPromoteResolutionActionDrop)}})
			}
			result, err := service.PromoteOverlay(t.Context(), "parent", id, in)
			testutil.FailErr(t, "promote", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion status %q", result.Status)
			}
			for _, name := range all {
				got, readErr := os.ReadFile(filepath.Join(source, name))
				body, modified := want[sourcefeed.Address{RootID: "root", Path: name}]
				if !modified {
					body = "original " + name
				}
				if readErr != nil || string(got) != body {
					t.Errorf("%q landed %q, err %v, expected %q", name, got, readErr, body)
				}
			}
			held := map[sourcefeed.Address]int{}
			for _, ref := range doc.held {
				held[sourcefeed.Address{RootID: ref.RootID, Path: ref.Path}]++
			}
			if len(held) != len(want) {
				t.Errorf("held %v, want %v", held, want)
			}
			for addr := range want {
				if held[addr] != 1 {
					t.Errorf("expected one hold for %v, got %v", addr, held)
				}
			}
			checkPromotedNames(t, service.Queue.(*SQLQueue).store.queries, "root", changed, want)
		})
	}
}
