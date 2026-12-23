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
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
)

// RememberCommandSourceDelivery credits exact delivered lines and whole documents
// from saved files or pinned editor revisions.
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
	doc, ok := commandSourceDocument(ctx, tc, documents, mapping.Source)
	if !ok {
		return
	}
	content := doc.Text
	if doc.EOL == "crlf" {
		content = strings.ReplaceAll(content, "\n", "\r\n")
	}
	if mapping.Source.Representation == toolcontract.OriginalEncodedBytes && doc.Encoding != textfile.UTF8 && doc.Encoding != textfile.UTF8BOM {
		return
	}
	raw, err := textfile.EncodeBounded(content, doc.Encoding, textfile.LimitsForRaw(max(int64(len(content))*4+4, 1)))
	if err != nil {
		return
	}
	if mapping.Source.Representation == toolcontract.LogicalUTF8LF {
		raw = []byte(doc.Text)
	}
	if mapping.Source.Representation == toolcontract.UTF8SourceBytes {
		// Text captures remove a BOM while preserving the source's line endings.
		raw = []byte(content)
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
	if mapping.Source.StartByte == 0 && mapping.Source.EndByte == int64(len(raw)) {
		documents.RememberAgentReadBytes(tc.Identity.ProjectID, tc.Identity.SessionID, doc, documentcore.ReadSource{
			ID: mapping.Source.SourceID, SHA256: mapping.Source.SHA256,
			Representation: string(mapping.Source.Representation), Bytes: int64(len(raw)),
		}, start, end)
	}
	// Discard partial boundary lines; seeing a fragment never authorizes replacing
	// the rest of that line.
	first := start
	if first > 0 && raw[first-1] != '\n' {
		n := bytes.IndexByte(raw[first:end], '\n')
		if n < 0 {
			return
		}
		first += int64(n + 1)
	}
	last := end
	if last < int64(len(raw)) && raw[last-1] != '\n' && raw[last] != '\n' && !(raw[last] == '\r' && last+1 < int64(len(raw)) && raw[last+1] == '\n' && doc.EOL == "crlf") {
		n := bytes.LastIndexByte(raw[first:last], '\n')
		if n < 0 {
			return
		}
		last = first + int64(n+1)
	}
	if last <= first {
		return
	}
	line := 1 + bytes.Count(raw[:first], []byte{'\n'})
	endLine := line + bytes.Count(bytes.TrimSuffix(raw[first:last], []byte{'\n'}), []byte{'\n'})
	documents.RememberAgentReadSpans(tc.Identity.ProjectID, tc.Identity.SessionID, doc, []documentcore.LineSpan{{StartLine: line, EndLine: endLine}})
}

// ObserveCommandCredentialDelivery records the exposure when content that a
// command returned came from a credential file.
func ObserveCommandCredentialDelivery(ctx context.Context, tc ToolContext, source toolcontract.SourcePin, content string) error {
	if tc.Effects.CredentialFiles == nil {
		return nil
	}
	if strings.HasPrefix(source.SourceID, "document:") {
		documents, ok := ProjectDocuments(tc)
		if !ok {
			return nil
		}
		doc, ok := commandSourceDocument(ctx, tc, documents, source)
		if !ok {
			return nil
		}
		return tc.recordCredentialDelivery(ctx, doc.RootID, doc.Path, doc.Path, content)
	}
	if location, ok := tc.ResolveSourceCapture(source.SourceID); ok {
		return tc.recordCredentialDelivery(ctx, location.RootID, location.Path, location.DisplayPath, content)
	}
	abs, rootless := strings.CutPrefix(source.SourceID, "disk:/")
	if !rootless {
		return nil
	}
	return tc.recordCredentialDelivery(ctx, "", abs, abs, content)
}

type pinnedCommandDocumentReader interface {
	ReadPinnedDocument(context.Context, string, string, int64) (EditorDocumentText, error)
}

func commandSourceDocument(ctx context.Context, tc ToolContext, documents EditorDocuments, source toolcontract.SourcePin) (EditorDocumentText, bool) {
	if id, pinned := strings.CutPrefix(source.SourceID, "document:"); pinned {
		reader, ok := documents.(pinnedCommandDocumentReader)
		revision, err := strconv.ParseInt(source.Revision, 10, 64)
		if !ok || id == "" || err != nil || revision <= 0 {
			return EditorDocumentText{}, false
		}
		doc, err := reader.ReadPinnedDocument(ctx, tc.Identity.ProjectID, id, revision)
		return doc, err == nil && doc.ID == id && doc.Revision == revision && !doc.Diverged
	}
	rootID, path, ok := commandReadDocumentLocation(tc, source.SourceID)
	if !ok {
		return EditorDocumentText{}, false
	}
	branch, err := tc.SourceBranch(rootID)
	if err != nil {
		return EditorDocumentText{}, false
	}
	doc, open, err := documents.OpenDocument(ctx, tc.Identity.ProjectID, branch, rootID, path)
	return doc, err == nil && open && !doc.Dirty && !doc.Diverged && !doc.Absent && source.Revision == "sha256:"+doc.BaseSHA256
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

// RememberCommandDocumentWindow credits the conversational read basis only
// when the exact whole shared-document window reached the model under its
// authenticated source identity and matching document ID and revision.
func RememberCommandDocumentWindow(ctx context.Context, tc ToolContext, window ProgramWindow) {
	if window.StartLine != 1 || window.Body == "" {
		return
	}
	if window.RootID == "" || window.ScopeRel == "" || window.ScopeRel == "." {
		return
	}
	if window.DocumentID == "" || window.DocumentRevision <= 0 {
		return
	}
	rootID := strings.TrimSpace(window.RootID)
	found := false
	for _, root := range tc.Source.Roots {
		if strings.TrimSpace(root.ID) == rootID {
			found = true
			break
		}
	}
	if !found || rootID == "" {
		return
	}
	documents, ok := ProjectDocuments(tc)
	if !ok {
		return
	}
	branch, err := tc.SourceBranch(rootID)
	if err != nil {
		return
	}
	doc, open, err := documents.OpenDocument(ctx, tc.Identity.ProjectID, branch, rootID, window.ScopeRel)
	if err != nil || !open {
		return
	}
	if doc.ID != window.DocumentID || doc.Revision != window.DocumentRevision {
		return
	}
	lines := toolkit.SplitLines(doc.Text)
	if !MatchesWholeDocumentWindow(doc, lines, window.StartLine, window.EndLine, window.Body) {
		return
	}
	documents.RememberAgentRead(tc.Identity.ProjectID, tc.Identity.SessionID, doc)
}
