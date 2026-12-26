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
	for _, mode := range []string{"both", "literal"} {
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
					want[sourcefeed.Address{RootID: "root", Path: name}] = "changed " + name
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
			preview, err := service.PreviewForSession(t.Context(), "parent", id, "full", nil)
			testutil.FailErr(t, "preview", err)
			t.Logf("preview %+v", preview)
			result, err := service.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{})
			t.Logf("result %+v, err %v, held %v, events %v", result, err, doc.held, changed)
			for _, name := range all {
				got, readErr := os.ReadFile(filepath.Join(source, name))
				t.Logf("%q landed %q, err %v", name, got, readErr)
				body, modified := want[sourcefeed.Address{RootID: "root", Path: name}]
				if !modified {
					body = "original " + name
				}
				if readErr != nil || string(got) != body {
					t.Errorf("%q expected %q", name, body)
				}
			}
			testutil.FailErr(t, "promote", err)
			for _, ref := range doc.held {
				if _, ok := want[sourcefeed.Address{RootID: ref.RootID, Path: ref.Path}]; !ok {
					t.Errorf("wrong hold %v", ref)
				}
			}
			checkPromotedNames(t, service.Queue.(*SQLQueue).store.queries, "root", changed, want)
		})
	}
}
