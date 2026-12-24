package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type commandDraftReader struct {
	EditorDocuments
	doc     EditorDocumentText
	content string
	whole   int
	spans   []documentcore.LineSpan
}

func (r *commandDraftReader) DraftFile(_ context.Context, project, document string, revision int64) (EditorDraftFile, error) {
	if project != "fixture-project" || document != r.doc.ID || revision != r.doc.Revision {
		return EditorDraftFile{}, errors.New("pin does not identify the fixture draft")
	}
	return EditorDraftFile{Document: r.doc, Content: r.content, Bytes: []byte(r.content)}, nil
}

func (r *commandDraftReader) RememberAgentRead(string, string, EditorDocumentText) { r.whole++ }

func (*commandDraftReader) RememberAgentReadBytes(string, string, EditorDocumentText, documentcore.ReadSource, int64, int64) {
}

func (r *commandDraftReader) RememberAgentReadSpans(_ string, _ string, _ EditorDocumentText, spans []documentcore.LineSpan) {
	r.spans = append(r.spans, spans...)
}

func TestRememberCommandDeliveryCreditsOnlyExactPinnedDraftBytes(t *testing.T) {
	draft := []byte("first line\nsecond line\n")
	for _, tc := range []struct {
		name       string
		revision   string
		delivered  []byte
		diskDigest string
		wantWhole  int
		wantSpans  int
	}{
		{"whole draft", "7", draft, textfile.SHA256(draft), 1, 0},
		{"complete prefix line", "7", []byte("first line\n"), textfile.SHA256(draft), 0, 1},
		{"screened output", "7", []byte("first line\n***********"), textfile.SHA256(draft), 0, 0},
		{"different revision", "5", draft, textfile.SHA256(draft), 0, 0},
		{"different content digest", "7", draft, textfile.SHA256([]byte("other")), 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &commandDraftReader{content: string(draft), doc: EditorDocumentText{
				ID: "fixture-document", Revision: 7, Text: string(draft), Encoding: textfile.UTF8, EOL: "lf", Dirty: true,
			}}
			tcCtx := ToolContext{
				Identity: InvocationIdentity{ProjectID: "fixture-project", SessionID: "fixture-session"},
				Source:   InvocationSource{SourceWorkspaceKind: api.SourceWorkspaceKindProject, EditorDocuments: reader},
			}
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{
				Working: 1 << 20, State: 12 * sourceblob.MaxRevisionContentBytes,
			})
			testutil.FailErr(t, "create program memory", err)
			mapping := toolcontract.StreamSourceMapping{
				Source: toolcontract.SourcePin{SourceID: "document:fixture-document", Revision: tc.revision,
					Representation: toolcontract.OriginalEncodedBytes, SHA256: tc.diskDigest, EndByte: int64(len(draft))},
				SourceEndByte: int64(len(tc.delivered)), OutputEndByte: int64(len(tc.delivered)),
			}
			RememberCommandSourceDelivery(t.Context(), tcCtx, memory, mapping, tc.delivered)
			if reader.whole != tc.wantWhole || len(reader.spans) != tc.wantSpans {
				t.Fatalf("delivery credited %d whole reads and %v spans, want %d whole and %d spans",
					reader.whole, reader.spans, tc.wantWhole, tc.wantSpans)
			}
			if len(reader.spans) > 0 && reader.spans[0] != (documentcore.LineSpan{StartLine: 1, EndLine: 1}) {
				t.Fatalf("credited prefix span = %+v, want line 1", reader.spans[0])
			}
		})
	}
}
