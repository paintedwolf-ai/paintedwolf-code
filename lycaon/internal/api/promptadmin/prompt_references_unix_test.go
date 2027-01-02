//go:build !windows

package promptadmin

import (
	"bytes"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/api/apitest"
)

func TestReferenceReplayDistinguishesBackslashesFromDirectories(t *testing.T) {
	dir := t.TempDir()
	const literal, sibling = `@a\b`, "@a/b"
	picture := makePNGBytes(t, color.RGBA{R: 255, A: 255})
	other := makePNGBytes(t, color.RGBA{B: 255, A: 255})
	for _, name := range []string{literal, sibling} {
		folder := filepath.Join(dir, name)
		testutil.FailErr(t, "make folder", os.MkdirAll(folder, 0o700))
		img, text := picture, "selected text"
		if name == sibling {
			img, text = other, "other text"
		}
		testutil.FailErr(t, "write image", os.WriteFile(filepath.Join(folder, "pic.png"), img, 0o600))
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(folder, "notes.txt"), []byte("trimmed"), 0o600))
		testutil.FailErr(t, "write selection", os.WriteFile(filepath.Join(folder, "notes.txt "), []byte(text+"\n"), 0o600))
	}
	registry := projecttest.NewRegistry(t)
	p, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: dir, Label: "a"}}})
	testutil.FailErr(t, "create project", err)
	root := p.SourceRoots()[0].ID
	caps, err := promptattach.LoadCaps()
	testutil.FailErr(t, "load caps", err)
	refs := &References{Projects: registry, Caps: caps}
	deps := refs.ReferenceDepsForProject(t.Context(), &wire.Session{ID: "replay", ProjectID: p.ID, WorkspaceRootID: root}, p)
	for _, name := range []string{literal, sibling} {
		folder, text, image := "./"+name, "./"+name+"/notes.txt ", "./"+name+"/pic.png"
		for range 2 {
			result, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
				apitest.NewPromptReferencePathFolder(wire.PromptReferencePathFolderPart{ProjectID: p.ID, RootID: root, Path: folder}),
				apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{ProjectID: p.ID, RootID: root, Path: text, StartLine: 1, EndLine: 1}),
				apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{ProjectID: p.ID, RootID: root, Path: image}),
			})
			testutil.FailErr(t, "attach folder, selection and image", err)
			if len(result.Parts) != 3 || len(result.Images) != 1 {
				t.Fatalf("got %d parts and %d images for %q", len(result.Parts), len(result.Images), name)
			}
			var replay [3]string
			for i, path := range []string{name, name + "/notes.txt ", name + "/pic.png"} {
				framed := result.Parts[i]
				part := framedContentPart(framed)
				part.Origin = wire.MessageOriginRetrieval
				replay[i] = part.Path
				if part.RootID != root || part.Source != path || part.Path != "./"+path || framed.SourceContext.Locations[0].Path != path {
					t.Fatalf("wrong address for %q: %+v", path, part)
				}
				forwarded, ok := promptattach.ForwardedAttachmentFromPart(part)
				if !ok || forwarded.Path != part.Path || !strings.Contains(part.Content, forwarded.Hint()) {
					t.Fatalf("original and forwarded locators differ for %q: %+v", path, part)
				}
			}
			wantText, wantImage := "selected text", picture
			if name == sibling {
				wantText, wantImage = "other text", other
			}
			if !strings.Contains(result.Parts[1].Fence, wantText) || !bytes.Equal(result.Images[0].Bytes, wantImage) {
				t.Fatalf("selection or image came from another path for %q", name)
			}
			folder, text, image = replay[0], replay[1], replay[2]
		}
	}
}
