package recall_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// shownWindow is a result that showed the first lines of a file, with what the
// test knows of it.
type shownWindow struct {
	handle, content, next string
	lines                 int
}

// sourceWorld plays what can happen to one file and to the results that show it.
type sourceWorld struct {
	*transcript
	t             *testing.T
	path, content string
	fault         recall.SourceNow
	faulty        bool
	shown         []shownWindow
	reads         int
}

func (w *sourceWorld) read(_ context.Context, _, path string) (recall.SourceNow, error) {
	w.reads++
	if path != w.path {
		w.t.Fatalf("read %s, want %s", path, w.path)
	}
	if w.faulty {
		return w.fault, nil
	}
	return recall.SourceNow{SHA256: textfile.StringSHA256(w.content)}, nil
}

func (w *sourceWorld) show(lines int) {
	w.t.Helper()
	end := 2 * lines
	pin := toolcontract.SourcePin{
		SourceID: "disk:root/" + w.path, Revision: "sha256:" + textfile.StringSHA256(w.content), SHA256: textfile.StringSHA256(w.content),
		Representation: toolcontract.OriginalEncodedBytes, EndByte: int64(len(w.content)),
	}
	seen, err := evidence.ConfirmDeliveredSource(w.path, pin, []byte(w.content), []byte(w.content[:end]),
		toolcontract.StreamSourceMapping{Source: pin, SourceEndByte: int64(end), OutputEndByte: int64(end)}, uuid.NewString(), uuid.NewString())
	testutil.FailErr(w.t, "confirm a window", err)
	handle, err := w.st.Evidence.CommitDeliveredSource(w.t.Context(), coordinatorSession, seen)
	testutil.FailErr(w.t, "record a window", err)
	w.deliverHandle(w.t, coordinatorSession, "command", w.content[:end], handle)
	for i := range w.shown {
		if w.shown[i].next == "" && w.shown[i].lines <= lines {
			w.shown[i].next = handle
		}
	}
	w.shown = append(w.shown, shownWindow{handle: handle, content: w.content, lines: lines})
}

func (w *sourceWorld) want(of shownWindow) string {
	switch {
	case w.faulty && w.fault.Refused:
		return "unauthorized"
	case w.faulty && w.fault.Missing:
		return "stale"
	case w.faulty:
		return "unavailable"
	case of.content == w.content:
		return "current"
	}
	return "stale"
}

// In every order of showing a file, changing it, restoring it and losing it, a
// result is current only while the file has the content it showed. A later result
// that takes its place says nothing of the file.
func TestAResultIsCurrentOnlyWhileItsFileHasTheContentItShowed(t *testing.T) {
	steps := map[string]func(*sourceWorld){
		"show a line":  func(w *sourceWorld) { w.show(1) },
		"show it all":  func(w *sourceWorld) { w.show(2) },
		"change it":    func(w *sourceWorld) { w.content, w.faulty = "a\nc\n", false },
		"restore it":   func(w *sourceWorld) { w.content, w.faulty = "a\nb\n", false },
		"remove it":    func(w *sourceWorld) { w.fault, w.faulty = recall.SourceNow{Missing: true}, true },
		"forbid it":    func(w *sourceWorld) { w.fault, w.faulty = recall.SourceNow{Refused: true}, true },
		"make it fail": func(w *sourceWorld) { w.fault, w.faulty = recall.SourceNow{}, true },
	}
	w := &sourceWorld{transcript: newTranscript(t), t: t}
	readers := &recordrelations.Readers{}
	w.svc.BindRelations(readers, recall.RelationCaller{ProjectID: projectID, Topology: recordrelations.Topology{SessionID: coordinatorSession}, Source: w.read})
	order := 0
	for first, one := range steps {
		for second, two := range steps {
			for third, three := range steps {
				order++
				w.path, w.content, w.faulty, w.shown = fmt.Sprintf("file%d.txt", order), "a\nb\n", false, nil
				w.show(1)
				one(w)
				two(w)
				three(w)
				w.reads = 0
				statement := recordrelations.WithStatementScope(t.Context())
				for _, of := range w.shown {
					rows, _, err := readers.Observations(statement, recordrelations.Request{Equal: map[string]any{"handle_id": of.handle}})
					testutil.FailErr(t, "read a result", err)
					if len(rows) != 1 || rows[0].SourceState == nil || *rows[0].SourceState != w.want(of) {
						t.Fatalf("%s, %s, %s: result %+v is %+v, want %s", first, second, third, of, rows, w.want(of))
					}
					if next := rows[0].SupersededBy; (next == nil) != (of.next == "") || next != nil && *next != of.next {
						t.Fatalf("%s, %s, %s: result %+v is superseded by %v", first, second, third, of, next)
					}
				}
				if w.reads != 1 {
					t.Fatalf("%s, %s, %s: one statement read the file %d times", first, second, third, w.reads)
				}
			}
		}
	}

	w.reads = 0
	_, plain := w.deliver(t, coordinatorSession, "grep", "a\n")
	rows, _, err := readers.Observations(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": plain}})
	testutil.FailErr(t, "read a result without its source", err)
	if len(rows) != 1 || rows[0].SourceState != nil {
		t.Errorf("a result that does not hold its source = %+v, want no answer", rows)
	}
	_, _, err = readers.Observations(t.Context(), recordrelations.Request{Columns: map[string]bool{"handle_id": true}})
	testutil.FailErr(t, "read handles", err)
	if w.reads != 0 {
		t.Errorf("files were read %d times without being asked about", w.reads)
	}
}
