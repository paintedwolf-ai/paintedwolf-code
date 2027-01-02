package toolhost

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubEditorDocs struct {
	mu              sync.Mutex
	docs            map[string]*tools.EditorDocumentText
	diskPaths       map[string]string
	reads           map[string]tools.EditorDocumentText
	applyCalls      int
	readWholeCalled int
}

func newStubEditorDocs() *stubEditorDocs {
	return &stubEditorDocs{
		docs:      map[string]*tools.EditorDocumentText{},
		diskPaths: map[string]string{},
		reads:     map[string]tools.EditorDocumentText{},
	}
}

func (s *stubEditorDocs) addOpen(rootID, relPath, absPath, id, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := textfile.SHA256([]byte(content))
	s.docs[rootID+"/"+relPath] = &tools.EditorDocumentText{
		ID:         id,
		RootID:     rootID,
		Path:       relPath,
		Revision:   1,
		Text:       content,
		BaseSHA256: sum,
		IsItsFile:  true,
		Encoding:   textfile.UTF8,
		EOL:        "lf",
	}
	s.diskPaths[id] = absPath
}

func (s *stubEditorDocs) docByPath(rootID, relPath string) tools.EditorDocumentText {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.docs[rootID+"/"+relPath]
}

func (s *stubEditorDocs) FreezeAgentReads(string, string) map[string]int64 {
	return nil
}

func (s *stubEditorDocs) RememberAgentRead(_ string, sessionID string, doc tools.EditorDocumentText) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[sessionID+"/"+doc.ID] = doc
	s.readWholeCalled++
}

func (*stubEditorDocs) RememberAgentReadBytes(string, string, tools.EditorDocumentText, documentcore.ReadSource, int64, int64) {
}

func (s *stubEditorDocs) AdvanceAgentRead(projectID, sessionID string, frozen *tools.AgentReadBases, edit tools.EditorDocumentEdit, doc tools.EditorDocumentText) {
	if doc.Text == strings.ReplaceAll(edit.Content, "\r\n", "\n") {
		s.RememberAgentRead(projectID, sessionID, doc)
		frozen.AdvanceBasis(doc.ID, doc.Revision)
	}
}

func (s *stubEditorDocs) AgentReadBase(_ context.Context, _, sessionID, documentID string, _ *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.reads[sessionID+"/"+documentID]
	if !ok {
		return tools.EditorDocumentText{}, tools.ErrEditorReadRequired
	}
	return doc, nil
}

func (s *stubEditorDocs) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.docs[rootID+"/"+path]
	if !ok {
		return tools.EditorDocumentText{}, false, nil
	}
	return *doc, true, nil
}

func (s *stubEditorDocs) PreviewAgentEdits(_ context.Context, _ string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tools.EditorDocumentPreview, 0, len(edits))
	for _, edit := range edits {
		for _, doc := range s.docs {
			if doc.ID == edit.DocumentID {
				out = append(out, tools.EditorDocumentPreview{
					Before:      *doc,
					After:       edit.Content,
					AfterSHA256: textfile.SHA256([]byte(edit.Content)),
					BeforeBytes: int64(len(doc.Text)),
					AfterBytes:  int64(len(edit.Content)),
				})
			}
		}
	}
	return out, nil
}

func (s *stubEditorDocs) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCalls++
	for _, doc := range s.docs {
		if doc.ID == edit.DocumentID {
			doc.Revision++
			doc.Text = edit.Content
			doc.BaseSHA256 = textfile.SHA256([]byte(edit.Content))
			if diskPath := s.diskPaths[doc.ID]; diskPath != "" {
				if err := os.WriteFile(diskPath, []byte(edit.Content), 0o644); err != nil {
					return tools.EditorDocumentApplied{}, err
				}
			}
			return tools.EditorDocumentApplied{Document: *doc, Saved: true}, nil
		}
	}
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}

// unsaved returns the documents at path, or under it with descendants, whose
// text no file holds.
func (s *stubEditorDocs) unsaved(rootID, path string, descendants bool) []*tools.EditorDocumentText {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*tools.EditorDocumentText
	for _, doc := range s.docs {
		if !doc.IsItsFile && doc.RootID == rootID && (doc.Path == path || descendants && (path == "" || strings.HasPrefix(doc.Path, path+"/"))) {
			out = append(out, doc)
		}
	}
	return out
}

func (s *stubEditorDocs) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string, descendants bool, visit func(tools.EditorDocumentState) error) error {
	for _, doc := range s.unsaved(rootID, path, descendants) {
		if err := visit(tools.EditorDocumentState{ID: doc.ID, RootID: doc.RootID, Path: doc.Path, BaseSHA256: doc.BaseSHA256, Revision: doc.Revision, DraftBytes: int64(len(doc.Text))}); err != nil {
			return err
		}
	}
	return nil
}
func (s *stubEditorDocs) DocumentRevisions(context.Context, string) (map[string]int64, error) {
	return nil, nil
}
func (s *stubEditorDocs) FirstTextSince(context.Context, string, string, int64, string) (int64, bool, error) {
	return 0, false, nil
}
func (s *stubEditorDocs) RetainRevision(context.Context, string, string, int64) error { return nil }
func (s *stubEditorDocs) SaveForAgentOperation(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string, descendants bool, _ tools.EditorAgentCall) error {
	for _, doc := range s.unsaved(rootID, path, descendants) {
		if err := os.WriteFile(s.diskPaths[doc.ID], []byte(doc.Text), 0o644); err != nil {
			return err
		}
		doc.BaseSHA256, doc.IsItsFile = textfile.SHA256([]byte(doc.Text)), true
	}
	return nil
}
func (s *stubEditorDocs) DraftFile(_ context.Context, _, documentID string, revision int64) (tools.EditorDraftFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range s.docs {
		if doc.ID == documentID && (revision == 0 || doc.Revision == revision) {
			return tools.EditorDraftFile{Document: *doc, Content: doc.Text, Bytes: []byte(doc.Text)}, nil
		}
	}
	return tools.EditorDraftFile{}, tools.ErrEditorDocumentMoved
}
func (s *stubEditorDocs) SaveForAgentLaunch(ctx context.Context, project string, branch sourcebranch.ID, call tools.EditorAgentCall, _ func(string, int64) bool) (tools.EditorLaunchSave, error) {
	return tools.EditorLaunchSave{}, s.SaveForAgentOperation(ctx, project, branch, "r1", "", true, call)
}
func (s *stubEditorDocs) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (s *stubEditorDocs) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}
