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

type recordedByteRead struct {
	project string
	session string
	docID   string
	source  documentcore.ReadSource
	start   int64
	end     int64
}

type commandDraftReader struct {
	EditorDocuments
	doc       EditorDocumentText
	content   string
	whole     int
	byteReads []recordedByteRead
}

func (r *commandDraftReader) DraftFile(_ context.Context, project, document string, revision int64) (EditorDraftFile, error) {
	if project != "fixture-project" || document != r.doc.ID || revision != r.doc.Revision {
		return EditorDraftFile{}, errors.New("pin does not identify the fixture draft")
	}
	return EditorDraftFile{Document: r.doc, Content: r.content, Bytes: []byte(r.content)}, nil
}

func (r *commandDraftReader) RememberAgentRead(string, string, EditorDocumentText) { r.whole++ }

func (r *commandDraftReader) RememberAgentReadBytes(project, session string, doc EditorDocumentText, source documentcore.ReadSource, start, end int64) {
	r.byteReads = append(r.byteReads, recordedByteRead{
		project: project,
		session: session,
		docID:   doc.ID,
		source:  source,
		start:   start,
		end:     end,
	})
}

func TestRememberCommandDeliveryCreditsOnlyExactPinnedDraftBytes(t *testing.T) {
	draft := []byte("first line\nsecond line\n")
	for _, tc := range []struct {
		name       string
		revision   string
		delivered  []byte
		diskDigest string
		wantWhole  int
		wantBytes  int
	}{
		{"whole draft", "7", draft, textfile.SHA256(draft), 1, 0},
		{"complete prefix line", "7", []byte("first line\n"), textfile.SHA256(draft), 0, 1},
		{"screened output", "7", []byte("first line\n***********"), textfile.SHA256(draft), 0, 0},
		{"different revision", "5", draft, textfile.SHA256(draft), 0, 0},
		{"different content digest", "7", draft, textfile.SHA256([]byte("other")), 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &commandDraftReader{content: string(draft), doc: EditorDocumentText{
				ID: "fixture-document", Revision: 7, Text: string(draft), Encoding: textfile.UTF8, EOL: "lf",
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
			RememberCommandSourceDeliveries(t.Context(), tcCtx, memory, []CommandSourceRead{{Mapping: mapping, Delivered: tc.delivered}})
			if reader.whole != tc.wantWhole || len(reader.byteReads) != tc.wantBytes {
				t.Fatalf("delivery credited %d whole reads and %d byte reads, want %d and %d",
					reader.whole, len(reader.byteReads), tc.wantWhole, tc.wantBytes)
			}
			if len(reader.byteReads) > 0 {
				wantRead := recordedByteRead{
					project: "fixture-project",
					session: "fixture-session",
					docID:   "fixture-document",
					source: documentcore.ReadSource{
						ID:             "document:fixture-document",
						SHA256:         textfile.SHA256(draft),
						Representation: string(toolcontract.OriginalEncodedBytes),
						Bytes:          int64(len(draft)),
					},
					start: 0,
					end:   int64(len(tc.delivered)),
				}
				if reader.byteReads[0] != wantRead {
					t.Fatalf("credited byte read = %+v, want %+v", reader.byteReads[0], wantRead)
				}
			}
		})
	}
}

func TestAddEmittedRecordPinKeepsRedirectedSinkForSameSource(t *testing.T) {
	out := &ToolInvocationOut{}
	base := EmittedRecordPin{
		SourceID: "record:findings/f-1",
		Relation: "findings",
		RecordID: "f-1",
		Sink:     RecordSinkStdout,
	}
	redirected := base
	redirected.Sink = RecordSinkRedirected

	out.AddEmittedRecordPin(base)
	out.AddEmittedRecordPin(base)
	out.AddEmittedRecordPin(redirected)
	out.AddEmittedRecordPin(redirected)

	if len(out.RecordDeliveries.Emitted) != 2 {
		t.Fatalf("emitted pins = %+v, want 2 distinct sinks for same SourceID", out.RecordDeliveries.Emitted)
	}
	if out.RecordDeliveries.Emitted[0].Sink != RecordSinkStdout || out.RecordDeliveries.Emitted[1].Sink != RecordSinkRedirected {
		t.Fatalf("emitted sinks = [%q, %q], want [stdout, redirected]", out.RecordDeliveries.Emitted[0].Sink, out.RecordDeliveries.Emitted[1].Sink)
	}
}
