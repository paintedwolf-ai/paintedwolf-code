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

// CommandSourceRead is one range of a source and the bytes of it that a command delivered.
type CommandSourceRead struct {
	Mapping   toolcontract.StreamSourceMapping
	Delivered []byte
}

// commandReadCredit is what one delivered range proves about a document.
type commandReadCredit struct {
	document EditorDocumentText
	source   documentcore.ReadSource
	whole    bool
}

// RememberCommandSourceDeliveries credits the exact bytes delivered from saved
// files or pinned editor revisions. Opening a document reads its file and writes
// to the store, so each source is opened once, however many ranges of it came.
func RememberCommandSourceDeliveries(ctx context.Context, tc ToolContext, memory *toolcontract.ProgramMemory, reads []CommandSourceRead) {
	documents, ok := ProjectDocuments(tc)
	if !ok || memory == nil {
		return
	}
	var sources []toolcontract.SourcePin
	ranges := map[toolcontract.SourcePin][]int{}
	for i, read := range reads {
		source := read.Mapping.Source
		if _, seen := ranges[source]; !seen {
			sources = append(sources, source)
		}
		ranges[source] = append(ranges[source], i)
	}
	credits := make([]commandReadCredit, len(reads))
	for _, source := range sources {
		proveCommandReads(ctx, tc, documents, memory, source, reads, ranges[source], credits)
	}
	// The newest source of a document decides what is remembered, so ranges are
	// credited in the order of their delivery.
	for i, credit := range credits {
		switch {
		case credit.document.ID == "":
		case credit.whole:
			documents.RememberAgentRead(tc.Identity.ProjectID, tc.Identity.SessionID, credit.document)
		default:
			documents.RememberAgentReadBytes(tc.Identity.ProjectID, tc.Identity.SessionID, credit.document, credit.source,
				reads[i].Mapping.SourceStartByte, reads[i].Mapping.SourceEndByte)
		}
	}
}

// proveCommandReads compares the ranges of one source with one reading of its
// document. A range that differs earns nothing.
func proveCommandReads(ctx context.Context, tc ToolContext, documents EditorDocuments, memory *toolcontract.ProgramMemory, source toolcontract.SourcePin, reads []CommandSourceRead, ranges []int, credits []commandReadCredit) {
	switch source.Representation {
	case toolcontract.OriginalEncodedBytes, toolcontract.UTF8SourceBytes, toolcontract.LogicalUTF8LF:
	default:
		return
	}
	if source.EndByte <= 0 || source.EndByte > sourceblob.MaxRevisionContentBytes {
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
	file, ok := commandSourceDocument(ctx, tc, documents, source)
	if !ok {
		return
	}
	doc, raw := file.Document, file.Bytes
	if source.Representation == toolcontract.OriginalEncodedBytes && doc.Encoding != textfile.UTF8 && doc.Encoding != textfile.UTF8BOM {
		return
	}
	if source.Representation == toolcontract.LogicalUTF8LF {
		raw = []byte(doc.Text)
	}
	if source.Representation == toolcontract.UTF8SourceBytes {
		// Text captures remove a BOM while preserving the source's line endings.
		raw = []byte(file.Content)
	}
	if textfile.SHA256(raw) != source.SHA256 {
		return
	}
	// The text goes with the admission above.
	doc.Text = ""
	size := int64(len(raw))
	for _, i := range ranges {
		start, end := reads[i].Mapping.SourceStartByte, reads[i].Mapping.SourceEndByte
		if start < 0 || end <= start || end > size || !bytes.Equal(raw[start:end], reads[i].Delivered) {
			continue
		}
		credits[i] = commandReadCredit{document: doc, whole: start == 0 && end == size, source: documentcore.ReadSource{
			ID: source.SourceID, SHA256: source.SHA256, Representation: string(source.Representation), Bytes: size,
		}}
	}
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
	if location, found := tc.ResolveSourceCapture(sourceID); found && location.RootID != "" {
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
