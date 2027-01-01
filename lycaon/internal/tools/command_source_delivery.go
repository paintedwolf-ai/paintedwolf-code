package tools

import (
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// RememberCommandSourceDelivery credits the exact bytes delivered from saved files
// or pinned editor revisions.
func RememberCommandSourceDelivery(ctx context.Context, tc ToolContext, memory *toolcontract.ProgramMemory, mapping toolcontract.StreamSourceMapping, delivered []byte) {
	documents, ok := ProjectDocuments(tc)
	if !ok {
		return
	}
	switch mapping.Source.Representation {
	case toolcontract.OriginalEncodedBytes, toolcontract.UTF8SourceBytes, toolcontract.LogicalUTF8LF:
	default:
		return
	}
	if memory == nil || mapping.Source.EndByte <= 0 || mapping.Source.EndByte > sourceblob.MaxRevisionContentBytes {
		return
	}
	// Opening reconciles a bounded editable snapshot, which may have grown since
	// capture. Admit its maximum text, database and encoding overlap before that
	// owner allocates; optional read credit never stops already delivered output.
	release, err := memory.ReserveProgramState(ctx, 12*sourceblob.MaxRevisionContentBytes)
	if err != nil {
		return
	}
	defer release()
	file, ok := commandSourceDocument(ctx, tc, documents, mapping.Source)
	if !ok {
		return
	}
	doc, raw := file.Document, file.Bytes
	if mapping.Source.Representation == toolcontract.OriginalEncodedBytes && doc.Encoding != textfile.UTF8 && doc.Encoding != textfile.UTF8BOM {
		return
	}
	if mapping.Source.Representation == toolcontract.LogicalUTF8LF {
		raw = []byte(doc.Text)
	}
	if mapping.Source.Representation == toolcontract.UTF8SourceBytes {
		// Text captures remove a BOM while preserving the source's line endings.
		raw = []byte(file.Content)
	}
	if textfile.SHA256(raw) != mapping.Source.SHA256 {
		return
	}
	start, end := mapping.SourceStartByte, mapping.SourceEndByte
	if start < 0 || end <= start || end > int64(len(raw)) || !bytes.Equal(raw[start:end], delivered) {
		return
	}
	if start == 0 && end == int64(len(raw)) {
		documents.RememberAgentRead(tc.Identity.ProjectID, tc.Identity.SessionID, doc)
		return
	}
	documents.RememberAgentReadBytes(tc.Identity.ProjectID, tc.Identity.SessionID, doc, documentcore.ReadSource{
		ID: mapping.Source.SourceID, SHA256: mapping.Source.SHA256,
		Representation: string(mapping.Source.Representation), Bytes: int64(len(raw)),
	}, start, end)
}

func commandSourceDocument(ctx context.Context, tc ToolContext, documents EditorDocuments, source toolcontract.SourcePin) (EditorDraftFile, bool) {
	if id, pinned := strings.CutPrefix(source.SourceID, "document:"); pinned {
		revision, err := strconv.ParseInt(source.Revision, 10, 64)
		if id == "" || err != nil || revision <= 0 {
			return EditorDraftFile{}, false
		}
		file, err := documents.DraftFile(ctx, tc.Identity.ProjectID, id, revision)
		return file, err == nil && file.Document.ID == id && file.Document.Revision == revision && !file.Document.Diverged
	}
	rootID, path, ok := commandReadDocumentLocation(tc, source.SourceID)
	if !ok {
		return EditorDraftFile{}, false
	}
	branch, err := tc.SourceBranch(rootID)
	if err != nil {
		return EditorDraftFile{}, false
	}
	opened, open, err := documents.OpenDocument(ctx, tc.Identity.ProjectID, branch, rootID, path)
	if err != nil || !open {
		return EditorDraftFile{}, false
	}
	file, err := documents.DraftFile(ctx, tc.Identity.ProjectID, opened.ID, 0)
	doc := file.Document
	return file, err == nil && doc.IsItsFile && source.Revision == "sha256:"+doc.BaseSHA256
}

// commandReadDocumentLocation resolves locations from the recorded stream
// mapping. An admitted outside read is captured by absolute path; only its
// delivered bytes may establish the outside document's conversational basis.
func commandReadDocumentLocation(tc ToolContext, sourceID string) (rootID, path string, ok bool) {
	if location, found := tc.ResolveSourceCapture(sourceID); found {
		return location.RootID, location.Path, true
	}
	abs, rootless := strings.CutPrefix(sourceID, "disk:/")
	if !rootless {
		return "", "", false
	}
	root, rel, found := tc.RecordedLocation(abs)
	if !found || !root.Outside {
		return "", "", false
	}
	return root.ID, rel, true
}
