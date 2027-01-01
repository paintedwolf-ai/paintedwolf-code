package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

type finishedFile struct {
	name, text, encoding string
	before, after        []byte
}

// finishedFiles changes text, encoding and line endings in every combination.
func finishedFiles(t *testing.T) []finishedFile {
	t.Helper()
	const text = "name: old\nnote: Grüße 😀\nlast: 1\n"
	changes := map[string]string{
		"same":  text,
		"lf":    strings.Replace(text, "old", "new", 1),
		"crlf":  strings.ReplaceAll(text, "\n", "\r\n"),
		"mixed": strings.Replace(text, "old\n", "new\r\n", 1),
	}
	var files []finishedFile
	for _, from := range testutil.SelfIdentifyingTextEncodings() {
		for _, to := range testutil.SelfIdentifyingTextEncodings() {
			for change, content := range changes {
				if from == to && change == "same" {
					continue
				}
				files = append(files, finishedFile{name: fmt.Sprintf("%s-%s-%s.txt", from, to, change), text: content, encoding: to,
					before: testutil.EncodeTextFixture(t, text, from), after: testutil.EncodeTextFixture(t, content, to)})
			}
		}
	}
	return files
}

func (f *revisionFixture) exactWrite(t *testing.T, name string, raw []byte) error {
	t.Helper()
	destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, name)
	testutil.FailErr(t, "capture "+name, err)
	_, err = f.write.Apply(t.Context(), native.WriteInput{Path: name, Exact: true, Bytes: raw, Admission: native.WriteExecutionPinned, Destination: destination}, f.tctx)
	return err
}

// What a command writes are the finished bytes of the file. An open document
// takes over their text, encoding and line endings; a file without one gets
// the same bytes, and either change is reviewed once by its real hashes.
func TestCommandOutputLandsTheSameInOpenAndClosedFiles(t *testing.T) {
	files := finishedFiles(t)
	seed := map[string]string{}
	for _, file := range files {
		seed[file.name] = string(file.before)
	}
	for _, state := range []string{"open", "unsaved", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newRevisionFixture(t, seed)
			if state == "closed" {
				f.tctx.Source.EditorDocuments = nil
			}
			for _, file := range files {
				if state == "unsaved" {
					f.personTypes(t, t.Context(), file.name, "a person's text\n")
				}
				var reviewed []tools.FileChange
				f.tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					reviewed = append(reviewed, changes...)
					return nil
				}
				testutil.FailErr(t, "write "+file.name, f.exactWrite(t, file.name, file.after))
				if got := f.disk(t, file.name); got != string(file.after) {
					t.Errorf("%s holds %q, want %q", file.name, got, file.after)
				}
				if len(reviewed) != 1 || reviewed[0].Preview.AfterSHA256 != textfile.SHA256(file.after) ||
					(state != "unsaved" && reviewed[0].Preview.BeforeSHA256 != textfile.SHA256(file.before)) {
					t.Errorf("%s was reviewed as %+v", file.name, reviewed)
				}
				if state == "closed" {
					continue
				}
				doc, ok, err := f.adapter.OpenDocument(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, file.name)
				testutil.FailErr(t, "document "+file.name, err)
				if !ok || !doc.IsItsFile || doc.Encoding != file.encoding || doc.Text != strings.ReplaceAll(file.text, "\r\n", "\n") {
					t.Errorf("%s is open as %+v", file.name, doc)
				}
			}
		})
	}
}

// Bytes that no document can hold land on a saved file whether or not it is
// open, and are refused where they would take unsaved text away.
func TestCommandOutputWithoutTextLandsOnSavedFiles(t *testing.T) {
	outputs := map[string]string{"binary": "\x00\x01\xff", "large": strings.Repeat("0123456789abcde\n", readcaps.MaxMutationBytes/16+1)}
	for _, state := range []string{"saved", "unsaved", "typed during the write"} {
		for kind, output := range outputs {
			for _, adds := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/append=%v", state, kind, adds), func(t *testing.T) {
					const name, text = "a.txt", "old\n"
					f := newRevisionFixture(t, map[string]string{name: text})
					if state == "unsaved" {
						f.personTypes(t, t.Context(), name, "typed\n")
					}
					f.tctx.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
						if state == "typed during the write" {
							f.personTypes(t, ctx, name, "typed\n")
						}
						return nil
					}
					destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, name)
					testutil.FailErr(t, "capture", err)
					_, err = f.write.Apply(t.Context(), native.WriteInput{Path: name, Exact: true, Append: adds, Source: strings.NewReader(output), SourceBytes: int64(len(output)),
						Admission: native.WriteExecutionPinned, Destination: destination}, f.tctx)
					want := output
					if adds {
						want = text + output
					}
					if state != "saved" {
						want = text
					}
					if (err == nil) != (state == "saved") || f.disk(t, name) != want {
						t.Fatalf("the write returned %v and left %d bytes, want %d", err, len(f.disk(t, name)), len(want))
					}
					if state == "saved" {
						return
					}
					doc, open, err := f.adapter.OpenDocument(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, name)
					if err != nil || !open || doc.Text != "typed\n" {
						t.Fatalf("the unsaved text is %+v, %v", doc, err)
					}
				})
			}
		}
	}
}

// A document keeps the encoding its file has until the file has another.
func TestCommandOutputKeepsTheEncodingWhenTheSaveFails(t *testing.T) {
	const text = "name: old\n"
	before := testutil.EncodeTextFixture(t, text, textfile.UTF16LEBOM)
	f := newRevisionFixture(t, map[string]string{"dir/a.txt": string(before)})
	dir := filepath.Join(f.root, "dir")
	testutil.FailErr(t, "hold the save", os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	var unpublished *native.UnpublishedWrite
	if err := f.exactWrite(t, "dir/a.txt", []byte(text)); !errors.As(err, &unpublished) {
		t.Fatalf("held write: %v", err)
	}
	doc, _, err := f.adapter.OpenDocument(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, "dir/a.txt")
	testutil.FailErr(t, "document", err)
	if doc.Encoding != textfile.UTF16LEBOM || f.disk(t, "dir/a.txt") != string(before) {
		t.Fatalf("document=%+v", doc)
	}
}

// personReplaces types into the open document and leaves its endings alone.
func (f *revisionFixture) personReplaces(t *testing.T, name, old, replacement string) {
	t.Helper()
	opened, err := f.service.Open(t.Context(), f.project, name, f.rootID, "", "window", nil)
	testutil.FailErr(t, "open "+name, err)
	_, err = f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         strings.Replace(opened.Draft, old, replacement, 1), EOL: opened.EOL, MixedEOL: opened.MixedEOL})
	testutil.FailErr(t, "type into "+name, err)
}

// Unsaved text is read, and added to, as the file its save would write: a line
// nobody changed keeps its ending.
func TestCommandsReadAndExtendUnsavedTextAsItsSavedFile(t *testing.T) {
	type unsaved struct{ held, extended string }
	want, seed := map[string]unsaved{}, map[string]string{}
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		for ending, text := range map[string]string{
			"lf": "one\ntwo\nthree\n", "crlf": "one\r\ntwo\r\nthree\r\n", "mixed": "one\r\ntwo\nthree\r\n",
		} {
			name := encoding + "-" + ending + ".txt"
			held := strings.Replace(text, "two", "TWO", 1)
			seed[name] = string(testutil.EncodeTextFixture(t, text, encoding))
			want[name] = unsaved{held: string(testutil.EncodeTextFixture(t, held, encoding)), extended: string(testutil.EncodeTextFixture(t, held+"four\n", encoding))}
		}
	}
	f := newRevisionFixture(t, seed)
	for name, file := range want {
		f.personReplaces(t, name, "two", "TWO")
		captured, err := f.revisions.CaptureBytes(t.Context(), f.tctx, name, 1<<20)
		testutil.FailErr(t, "capture "+name, err)
		if string(captured.Bytes) != file.held {
			t.Errorf("%s is read as %q, want %q", name, captured.Bytes, file.held)
		}
		captured.Close()
		destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, name)
		testutil.FailErr(t, "capture destination "+name, err)
		var reviewed []tools.FileChange
		f.tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed = append(reviewed, changes...)
			return nil
		}
		_, err = f.write.Apply(t.Context(), native.WriteInput{Path: name, Exact: true, Append: true, Bytes: []byte(strings.TrimPrefix(file.extended, file.held)),
			Admission: native.WriteExecutionPinned, Destination: destination}, f.tctx)
		testutil.FailErr(t, "append to "+name, err)
		if len(reviewed) != 1 || reviewed[0].Preview.BeforeSHA256 != textfile.SHA256([]byte(file.held)) || reviewed[0].Preview.AfterSHA256 != textfile.SHA256([]byte(file.extended)) {
			t.Errorf("%s was reviewed as %+v", name, reviewed)
		}
		if got := f.disk(t, name); got != file.extended {
			t.Errorf("%s holds %q after the append, want %q", name, got, file.extended)
		}
	}
}

// What cat shows of an open file is a read, so the agent may edit the file, and
// the lines it leaves keep their endings. No line end is added to the last one.
// UTF-16 is shown as the text it holds, UTF-8 also as its bytes.
func TestAFileShownByACommandCanBeEdited(t *testing.T) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		for ending, text := range map[string]string{"lf": "one\ntwo\nthree", "crlf": "one\r\ntwo\r\nthree", "mixed": "one\r\ntwo\nthree"} {
			for _, unsaved := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s-%s-unsaved=%v", encoding, ending, unsaved), func(t *testing.T) {
					f := newRevisionFixture(t, map[string]string{"a.txt": string(testutil.EncodeTextFixture(t, text, encoding))})
					if unsaved {
						f.personReplaces(t, "a.txt", "two", "TWO")
						text = strings.Replace(text, "two", "TWO", 1)
					}
					shown := []byte(text)
					var revision toolcontract.ExecutionRevision
					if encoding == textfile.UTF16LEBOM || encoding == textfile.UTF16BEBOM {
						source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "a.txt")
						testutil.FailErr(t, "show the text", err)
						defer source.Close()
						if source.Content != text {
							t.Fatalf("shown as %q", source.Content)
						}
						revision = source.Revision
					} else {
						source, err := f.revisions.CaptureBytes(t.Context(), f.tctx, "a.txt", 1<<20)
						testutil.FailErr(t, "show the bytes", err)
						defer source.Close()
						shown = testutil.EncodeTextFixture(t, text, encoding)
						if string(source.Bytes) != string(shown) {
							t.Fatalf("shown as %q", source.Bytes)
						}
						revision = source.Revision
					}
					pin, ok := revision.SourcePin()
					if !ok {
						t.Fatal("what was shown has no source")
					}
					memory, err := toolcontract.NewProgramMemory(limits)
					testutil.FailErr(t, "memory", err)
					size := int64(len(shown))
					tools.RememberCommandSourceDeliveries(t.Context(), f.tctx, memory, []tools.CommandSourceRead{{Mapping: toolcontract.StreamSourceMapping{Source: pin, SourceEndByte: size, OutputEndByte: size}, Delivered: shown}})
					edited := strings.ReplaceAll(strings.Replace(text, "one", "ONE", 1), "\r\n", "\n")
					_, err = f.write.Apply(t.Context(), native.WriteInput{Path: "a.txt", Content: edited}, f.tctx)
					testutil.FailErr(t, "edit what was shown", err)
					want := strings.Replace(text, "one", "ONE", 1)
					if ending == "mixed" {
						// The changed line takes the document's ending.
						want = edited
					}
					if got := f.disk(t, "a.txt"); got != string(testutil.EncodeTextFixture(t, want, encoding)) {
						t.Errorf("a.txt holds %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// interruptedDocuments lets a person act once after a named question.
type interruptedDocuments struct {
	editorDocumentsAdapter
	after string
	once  sync.Once
	act   func()
}

func (d *interruptedDocuments) answered(question string) {
	if question == d.after {
		d.once.Do(d.act)
	}
}

func (d *interruptedDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	doc, ok, err := d.editorDocumentsAdapter.OpenDocument(ctx, projectID, branch, rootID, path)
	d.answered("open")
	return doc, ok, err
}

func (d *interruptedDocuments) DraftFile(ctx context.Context, projectID, documentID string, revision int64) (tools.EditorDraftFile, error) {
	file, err := d.editorDocumentsAdapter.DraftFile(ctx, projectID, documentID, revision)
	d.answered("file")
	return file, err
}

func (d *interruptedDocuments) RetainRevision(ctx context.Context, projectID, documentID string, revision int64) error {
	err := d.editorDocumentsAdapter.RetainRevision(ctx, projectID, documentID, revision)
	d.answered("retain")
	return err
}

func TestACommandReadsTextTypedWhileItOpensTheFile(t *testing.T) {
	f := newRevisionFixture(t, map[string]string{"a.txt": "one\r\ntwo\n"})
	f.personReplaces(t, "a.txt", "two", "three")
	f.tctx.Source.EditorDocuments = &interruptedDocuments{editorDocumentsAdapter: f.adapter, after: "open", act: func() { f.personReplaces(t, "a.txt", "three", "four") }}
	captured, err := f.revisions.CaptureBytes(t.Context(), f.tctx, "a.txt", 1<<20)
	testutil.FailErr(t, "read while the person types", err)
	defer captured.Close()
	if string(captured.Bytes) != "one\r\nfour\n" || captured.Revision.ContentSHA256 != textfile.SHA256(captured.Bytes) {
		t.Fatalf("read %q as %+v", captured.Bytes, captured.Revision)
	}
}

func (f *revisionFixture) personSaves(t *testing.T, name string) {
	t.Helper()
	opened, err := f.service.Open(t.Context(), f.project, name, f.rootID, "", "window", nil)
	testutil.FailErr(t, "open "+name, err)
	_, err = f.service.Save(t.Context(), f.project, opened.ID, "window", uuid.NewString(), "", 0, opened.Revision)
	testutil.FailErr(t, "save "+name, err)
}

// Whenever a person's save lands, an append is refused or adds its line, and no
// other line changes its ending.
func TestAnAppendAroundASaveKeepsTheOtherLines(t *testing.T) {
	const held, added = "one\r\nTWO\nthree\r\n", "four\n"
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		for _, after := range []string{"open", "file", "retain"} {
			t.Run(encoding+"-"+after, func(t *testing.T) {
				f := newRevisionFixture(t, map[string]string{"a.txt": string(testutil.EncodeTextFixture(t, strings.Replace(held, "TWO", "two", 1), encoding))})
				f.personReplaces(t, "a.txt", "two", "TWO")
				destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "a.txt")
				testutil.FailErr(t, "capture", err)
				saved := false
				f.tctx.Source.EditorDocuments = &interruptedDocuments{editorDocumentsAdapter: f.adapter, after: after, act: func() { saved = true; f.personSaves(t, "a.txt") }}
				whole, start := testutil.EncodeTextFixture(t, held+added, encoding), testutil.EncodeTextFixture(t, held, encoding)
				_, err = f.write.Apply(t.Context(), native.WriteInput{Path: "a.txt", Exact: true, Append: true, Bytes: whole[len(start):],
					Admission: native.WriteExecutionPinned, Destination: destination}, f.tctx)
				want := whole
				if err != nil {
					requireRevisionConflict(t, err, toolcontract.DestinationRevision)
					want = start
				}
				if got := f.disk(t, "a.txt"); !saved || got != string(want) {
					t.Fatalf("saved=%v, the append ended with %v and the file holds %q, want %q", saved, err, got, want)
				}
			})
		}
	}
}

// A save after the agent read unsaved text does not take the read away.
func TestAnEditFollowsTheSaveOfTheTextItRead(t *testing.T) {
	f := newRevisionFixture(t, map[string]string{"a.txt": "one\r\ntwo\nthree\r\n"})
	f.personReplaces(t, "a.txt", "two", "TWO")
	read, _, err := f.adapter.OpenDocument(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, "a.txt")
	testutil.FailErr(t, "read", err)
	f.adapter.RememberAgentRead(f.project.ID, f.session, read)
	f.personSaves(t, "a.txt")
	_, err = f.write.Apply(t.Context(), native.WriteInput{Path: "a.txt", Content: "one\nTWO\nthree\nfour\n"}, f.tctx)
	testutil.FailErr(t, "edit", err)
	if got := f.disk(t, "a.txt"); !strings.HasPrefix(got, "one\r\nTWO\nthree\r\nfour") {
		t.Fatalf("a.txt holds %q", got)
	}
}
