package pythondocuments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type moveErrorEditorBridge struct {
	captureErr error
	openPaths  map[string]EditorDraft
}

func (b *moveErrorEditorBridge) CaptureDraft(_ context.Context, _, _, relPath string) (EditorDraft, bool, error) {
	if b.captureErr != nil {
		return EditorDraft{}, false, b.captureErr
	}
	draft, ok := b.openPaths[relPath]
	return draft, ok, nil
}

func (b *moveErrorEditorBridge) PublishDraft(context.Context, string, string, string, DocumentRevision, []byte) (DocumentRevision, bool, error) {
	return DocumentRevision{}, false, errors.New("unexpected PublishDraft call")
}

type failOnRenameDoor struct {
	renamed int
}

func (d *failOnRenameDoor) ApplyFile(context.Context, PublishWriteRequest) (PublishResult, error) {
	return PublishResult{}, nil
}
func (d *failOnRenameDoor) RemovePath(context.Context, PublishDeleteRequest) (PublishResult, error) {
	return PublishResult{}, nil
}
func (d *failOnRenameDoor) RenamePath(context.Context, PublishMoveRequest) (PublishResult, error) {
	d.renamed++
	return PublishResult{}, nil
}
func (d *failOnRenameDoor) MkdirPath(context.Context, PublishMkdirRequest) (PublishResult, error) {
	return PublishResult{}, nil
}
func (d *failOnRenameDoor) SetTimesPath(context.Context, PublishSetTimesRequest) (PublishResult, error) {
	return PublishResult{}, nil
}

func TestHostDocumentStorePublishMoveFailsClosedOnOpenTargetErrors(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	roots := []HostRootConfig{{ID: "r1", Dir: dir}}

	t.Run("capture_draft_error_propagates_without_rename", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("src\n"), 0o600); err != nil {
			t.Fatalf("seed src.txt: %v", err)
		}
		wantErr := errors.New("editor capture unavailable")
		door := &failOnRenameDoor{}
		store := NewHostDocumentStore(roots, &moveErrorEditorBridge{captureErr: wantErr}, door)
		_, err := store.PublishMove(ctx, PublishMoveRequest{
			Source: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
			Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("PublishMove err = %v, want %v", err, wantErr)
		}
		if door.renamed != 0 {
			t.Fatalf("PublishMove fell through to RenamePath %d times", door.renamed)
		}
	})

	t.Run("source_read_failure_for_open_target_propagates_without_rename", func(t *testing.T) {
		door := &failOnRenameDoor{}
		bridge := &moveErrorEditorBridge{
			openPaths: map[string]EditorDraft{
				"dst.txt": {DocumentID: "doc-dst", Revision: "1", Bytes: []byte("open\n")},
			},
		}
		store := NewHostDocumentStore(roots, bridge, door)
		_, err := store.PublishMove(ctx, PublishMoveRequest{
			Source: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "missing.txt"},
			Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
		})
		if !errors.Is(err, pythonruntime.ErrnoENOENT) {
			t.Fatalf("PublishMove err = %v, want %v", err, pythonruntime.ErrnoENOENT)
		}
		if door.renamed != 0 {
			t.Fatalf("PublishMove fell through to RenamePath %d times", door.renamed)
		}
	})
}
