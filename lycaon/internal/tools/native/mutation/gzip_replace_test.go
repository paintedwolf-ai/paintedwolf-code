package mutation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestGzipAndGunzipDuplicateOperands(t *testing.T) {
	for _, askMode := range []struct {
		name string
		asks bool
	}{
		{name: "no_ask_grant", asks: false},
		{name: "with_review", asks: true},
	} {
		t.Run(askMode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				cmd      []string
				src      string
				dst      string
				seedSrc  func(*testing.T) []byte
				checkDst func(*testing.T, []byte)
			}{
				{
					name:    "gzip_no_force",
					cmd:     []string{"gzip", "a.txt", "a.txt"},
					src:     "a.txt",
					dst:     "a.txt.gz",
					seedSrc: func(*testing.T) []byte { return []byte("alpha\n") },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if s := gunzipString(t, got); s != "alpha\n" {
							t.Fatalf("a.txt.gz decoded = %q, want %q", s, "alpha\n")
						}
					},
				},
				{
					name:    "gzip_force",
					cmd:     []string{"gzip", "-f", "a.txt", "a.txt"},
					src:     "a.txt",
					dst:     "a.txt.gz",
					seedSrc: func(*testing.T) []byte { return []byte("alpha\n") },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if s := gunzipString(t, got); s != "alpha\n" {
							t.Fatalf("a.txt.gz decoded = %q, want %q", s, "alpha\n")
						}
					},
				},
				{
					name:    "gunzip_no_force",
					cmd:     []string{"gunzip", "a.txt.gz", "a.txt.gz"},
					src:     "a.txt.gz",
					dst:     "a.txt",
					seedSrc: func(t *testing.T) []byte { return gzipBytes(t, []byte("alpha\n")) },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if string(got) != "alpha\n" {
							t.Fatalf("a.txt = %q, want %q", string(got), "alpha\n")
						}
					},
				},
				{
					name:    "gunzip_force",
					cmd:     []string{"gunzip", "-f", "a.txt.gz", "a.txt.gz"},
					src:     "a.txt.gz",
					dst:     "a.txt",
					seedSrc: func(t *testing.T) []byte { return gzipBytes(t, []byte("alpha\n")) },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if string(got) != "alpha\n" {
							t.Fatalf("a.txt = %q, want %q", string(got), "alpha\n")
						}
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := newHarness(t, nil)
					testutil.FailErr(t, "seed "+tc.src, os.WriteFile(h.path(tc.src), tc.seedSrc(t), 0o644))
					h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) {
						return askMode.asks, nil
					}
					h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
						return nil
					}

					r := h.run("", tc.cmd...)
					if r.result.Status == 0 {
						t.Fatalf("%v succeeded unexpectedly; stderr=%q", tc.cmd, r.stderr)
					}
					if !strings.Contains(r.stderr, tc.src) {
						t.Fatalf("%v stderr = %q, want missing source %q named", tc.cmd, r.stderr, tc.src)
					}
					if strings.Contains(r.stderr, "already exists") {
						t.Fatalf("%v stderr = %q, must not blame existing output %q", tc.cmd, r.stderr, tc.dst)
					}
					if !h.absent(tc.src) {
						t.Fatalf("%v left source %q behind", tc.cmd, tc.src)
					}
					dstBytes, err := os.ReadFile(h.path(tc.dst))
					testutil.FailErr(t, "read "+tc.dst, err)
					tc.checkDst(t, dstBytes)
				})
			}
		})
	}
}

func TestGzipAndGunzipSourceChangedBetweenAskAndAnswer(t *testing.T) {
	for _, op := range []struct {
		name      string
		cmd       []string
		src       string
		dst       string
		initial   func(*testing.T) []byte
		modified  func(*testing.T) []byte
		checkKept func(*testing.T, []byte)
		checkDst  func(*testing.T, []byte)
	}{
		{
			name:     "gzip",
			cmd:      []string{"gzip", "a.txt"},
			src:      "a.txt",
			dst:      "a.txt.gz",
			initial:  func(*testing.T) []byte { return []byte("original content\n") },
			modified: func(*testing.T) []byte { return []byte("updated content!\n") },
			checkKept: func(t *testing.T, got []byte) {
				t.Helper()
				if string(got) != "updated content!\n" {
					t.Fatalf("kept a.txt = %q, want %q", string(got), "updated content!\n")
				}
			},
			checkDst: func(t *testing.T, got []byte) {
				t.Helper()
				if s := gunzipString(t, got); s != "original content\n" {
					t.Fatalf("a.txt.gz decoded = %q, want %q", s, "original content\n")
				}
			},
		},
		{
			name:     "gunzip",
			cmd:      []string{"gunzip", "a.txt.gz"},
			src:      "a.txt.gz",
			dst:      "a.txt",
			initial:  func(t *testing.T) []byte { return gzipBytes(t, []byte("original content\n")) },
			modified: func(t *testing.T) []byte { return gzipBytes(t, []byte("updated content!\n")) },
			checkKept: func(t *testing.T, got []byte) {
				t.Helper()
				if s := gunzipString(t, got); s != "updated content!\n" {
					t.Fatalf("kept a.txt.gz decoded = %q, want %q", s, "updated content!\n")
				}
			},
			checkDst: func(t *testing.T, got []byte) {
				t.Helper()
				if string(got) != "original content\n" {
					t.Fatalf("a.txt = %q, want %q", string(got), "original content\n")
				}
			},
		},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, mutate := range []struct {
				name         string
				wantConflict bool
				apply        func(*testing.T, string, []byte, []byte)
			}{
				{
					name:         "modified_in_place",
					wantConflict: true,
					apply: func(t *testing.T, path string, _, next []byte) {
						t.Helper()
						testutil.FailErr(t, "overwrite in place", os.WriteFile(path, next, 0o644))
					},
				},
				{
					name:         "removed_and_recreated_different_bytes",
					wantConflict: true,
					apply: func(t *testing.T, path string, _, next []byte) {
						t.Helper()
						testutil.FailErr(t, "remove original", os.Remove(path))
						testutil.FailErr(t, "recreate file with new bytes", os.WriteFile(path, next, 0o644))
					},
				},
				{
					name:         "removed_and_recreated_same_bytes",
					wantConflict: false,
					apply: func(t *testing.T, path string, orig, _ []byte) {
						t.Helper()
						testutil.FailErr(t, "remove original", os.Remove(path))
						testutil.FailErr(t, "recreate file with same bytes", os.WriteFile(path, orig, 0o644))
						future := time.Now().Add(2 * time.Second)
						testutil.FailErr(t, "bump mtime", os.Chtimes(path, future, future))
					},
				},
			} {
				t.Run(mutate.name, func(t *testing.T) {
					h := newHarness(t, nil)
					origBytes := op.initial(t)
					nextBytes := op.modified(t)
					testutil.FailErr(t, "seed "+op.src, os.WriteFile(h.path(op.src), origBytes, 0o644))

					mutated := false
					h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) {
						return true, nil
					}
					h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
						if !mutated {
							mutated = true
							mutate.apply(t, h.path(op.src), origBytes, nextBytes)
						}
						return nil
					}

					r := h.run("", op.cmd...)
					if !mutate.wantConflict {
						if r.err != nil || r.result.Status != 0 {
							t.Fatalf("%v failed after %s: status=%d err=%v stderr=%q", op.cmd, mutate.name, r.result.Status, r.err, r.stderr)
						}
						if !h.absent(op.src) {
							t.Fatalf("%v left source %q behind after identical recreation", op.cmd, op.src)
						}
						dstBytes, err := os.ReadFile(h.path(op.dst))
						testutil.FailErr(t, "read "+op.dst, err)
						op.checkDst(t, dstBytes)
						return
					}
					if r.err == nil {
						t.Fatalf("%v succeeded after %s, want revision conflict", op.cmd, mutate.name)
					}
					var conflict *native.ExecutionRevisionConflict
					if !errors.As(r.err, &conflict) {
						t.Fatalf("%v err = %T (%v), want *native.ExecutionRevisionConflict", op.cmd, r.err, r.err)
					}
					if conflict.Path != op.src || !strings.Contains(r.err.Error(), op.src) {
						t.Fatalf("%v conflict must name %q; path=%q err=%q", op.cmd, op.src, conflict.Path, r.err.Error())
					}
					if conflict.Pinned.ContentSHA256 == "" || conflict.Current.ContentSHA256 == "" {
						t.Fatalf("%v conflict missing pinned/current revisions: pinned=%+v current=%+v", op.cmd, conflict.Pinned, conflict.Current)
					}
					if !h.absent(op.dst) {
						t.Fatalf("%v published %q even though %q changed before execution", op.cmd, op.dst, op.src)
					}
					keptBytes, err := os.ReadFile(h.path(op.src))
					testutil.FailErr(t, "read kept "+op.src, err)
					op.checkKept(t, keptBytes)
				})
			}
		})
	}
}

func TestGzipSourceChangedBetweenPublishAndRemove(t *testing.T) {
	h := newHarness(t, map[string]string{"a.txt": "original content\n"})
	mutated := false
	// Leave FileChangeAsks nil so ReviewBatch does not run ahead of execution;
	// mutate a.txt as a.txt.gz is being published so Delete's expected-revision
	// check catches the post-publish change and keeps a.txt intact.
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, ch := range changes {
			if !mutated && filepath.Base(ch.Path) == "a.txt.gz" {
				mutated = true
				testutil.FailErr(t, "mutate source during publish", os.WriteFile(h.path("a.txt"), []byte("newer content\n"), 0o644))
			}
		}
		return nil
	}

	r := h.run("", "gzip", "a.txt")
	if !mutated {
		t.Fatalf("publish review hook did not fire for a.txt.gz (status=%d err=%v stderr=%q)", r.result.Status, r.err, r.stderr)
	}
	if r.err == nil {
		t.Fatal("gzip succeeded after source changed between publish and remove, want revision conflict")
	}
	var conflict *native.ExecutionRevisionConflict
	if !errors.As(r.err, &conflict) {
		t.Fatalf("err = %T (%v), want *native.ExecutionRevisionConflict", r.err, r.err)
	}
	if conflict.Path != "a.txt" || !strings.Contains(r.err.Error(), "a.txt") {
		t.Fatalf("conflict must name a.txt; path=%q err=%q", conflict.Path, r.err.Error())
	}
	if conflict.Pinned.ContentSHA256 == "" || conflict.Current.ContentSHA256 == "" {
		t.Fatalf("conflict missing pinned/current revisions: pinned=%+v current=%+v", conflict.Pinned, conflict.Current)
	}
	if h.absent("a.txt.gz") {
		t.Fatal("expected a.txt.gz to be published before removal check ran")
	}
	keptBytes, err := os.ReadFile(h.path("a.txt"))
	testutil.FailErr(t, "read kept a.txt", err)
	if string(keptBytes) != "newer content\n" {
		t.Fatalf("kept a.txt = %q, want %q", string(keptBytes), "newer content\n")
	}
}

type unsavedEditorAdapter struct {
	testEditorAdapter
}

func (a unsavedEditorAdapter) VisitUnsavedDocuments(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, descendants bool, visit func(tools.EditorDocumentState) error) error {
	return a.service.VisitUnsavedDocuments(ctx, projectID, branch, rootID, path, descendants, func(d editordoc.DocumentPathState) error {
		return visit(tools.EditorDocumentState{ID: d.ID, RootID: d.RootID, Path: d.Path, Revision: d.Revision, BaseSHA256: d.BaseSHA256, Absent: d.Absent})
	})
}

func (a unsavedEditorAdapter) SaveForAgentOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, descendants bool, call tools.EditorAgentCall) error {
	return a.service.SaveForAgentOperation(ctx, projectID, branch, rootID, path, descendants, editordoc.AgentCall{
		SessionID:  call.SessionID,
		Turn:       call.Turn,
		ToolCallID: call.ToolCallID,
		ToolName:   call.ToolName,
	})
}

func TestGzipAndGunzipPreserveUnsavedEditorText(t *testing.T) {
	h := newHarness(t, map[string]string{"a.txt": "saved line\n"})
	svc, _ := wireRealEditorDocs(t, h)
	h.tc.Source.EditorDocuments = unsavedEditorAdapter{testEditorAdapter: testEditorAdapter{service: svc}}
	h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) { return true, nil }
	h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }

	ctx := t.Context()
	opened, ok, err := svc.OpenText(ctx, h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "a.txt")
	testutil.FailErr(t, "open a.txt", err)
	if !ok {
		t.Fatal("expected open document for a.txt")
	}
	unsavedText := "saved line\nunsaved typed line\n"
	_, err = svc.ReplaceSnapshot(ctx, opened.ID, h.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window-1", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         unsavedText,
		EOL:             "lf",
	})
	testutil.FailErr(t, "apply unsaved edit", err)

	gz := h.run("", "gzip", "a.txt")
	if gz.err != nil || gz.result.Status != 0 {
		var conflict *native.ExecutionRevisionConflict
		if errors.As(gz.err, &conflict) {
			t.Fatalf("gzip a.txt with unsaved text failed: status=%d err=%v pinned=%+v current=%+v cause=%v stderr=%q", gz.result.Status, gz.err, conflict.Pinned, conflict.Current, conflict.Cause, gz.stderr)
		}
		t.Fatalf("gzip a.txt with unsaved text failed: status=%d err=%v stderr=%q", gz.result.Status, gz.err, gz.stderr)
	}
	if !h.absent("a.txt") {
		t.Fatal("gzip left a.txt behind")
	}
	gzBytes, err := os.ReadFile(h.path("a.txt.gz"))
	testutil.FailErr(t, "read a.txt.gz", err)
	if got := gunzipString(t, gzBytes); got != unsavedText {
		t.Fatalf("a.txt.gz decoded = %q, want %q", got, unsavedText)
	}

	un := h.run("", "gunzip", "a.txt.gz")
	if un.err != nil || un.result.Status != 0 {
		t.Fatalf("gunzip a.txt.gz failed: status=%d err=%v stderr=%q", un.result.Status, un.err, un.stderr)
	}
	if !h.absent("a.txt.gz") {
		t.Fatal("gunzip left a.txt.gz behind")
	}
	restored, err := os.ReadFile(h.path("a.txt"))
	testutil.FailErr(t, "read restored a.txt", err)
	if string(restored) != unsavedText {
		t.Fatalf("restored a.txt = %q, want %q", string(restored), unsavedText)
	}
}

func TestGzipAndGunzipSymlinks(t *testing.T) {
	for _, op := range []struct {
		name      string
		cmd       string
		linkName  string
		linkOut   string
		otherName string
		otherOut  string
		seed      func(*testing.T, []byte) []byte
		checkOut  func(*testing.T, []byte, string)
	}{
		{
			name:      "gzip",
			cmd:       "gzip",
			linkName:  "link.txt",
			linkOut:   "link.txt.gz",
			otherName: "other.txt",
			otherOut:  "other.txt.gz",
			seed:      func(_ *testing.T, b []byte) []byte { return b },
			checkOut: func(t *testing.T, got []byte, want string) {
				t.Helper()
				if s := gunzipString(t, got); s != want {
					t.Fatalf("decoded = %q, want %q", s, want)
				}
			},
		},
		{
			name:      "gunzip",
			cmd:       "gunzip",
			linkName:  "link.txt.gz",
			linkOut:   "link.txt",
			otherName: "other.txt.gz",
			otherOut:  "other.txt",
			seed:      gzipBytes,
			checkOut: func(t *testing.T, got []byte, want string) {
				t.Helper()
				if string(got) != want {
					t.Fatalf("decoded = %q, want %q", string(got), want)
				}
			},
		},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, kind := range []string{"inside_project", "outside_unapproved", "outside_approved", "dangling"} {
				for _, force := range []bool{false, true} {
					sub := kind + "_no_force"
					if force {
						sub = kind + "_force"
					}
					t.Run(sub, func(t *testing.T) {
						h := newHarness(t, nil)
						testutil.FailErr(t, "seed other", os.WriteFile(h.path(op.otherName), op.seed(t, []byte("other\n")), 0o644))

						var targetAbs string
						switch kind {
						case "inside_project":
							targetAbs = h.path("target.data")
							testutil.FailErr(t, "seed inside target", os.WriteFile(targetAbs, op.seed(t, []byte("linked\n")), 0o644))
						case "outside_unapproved", "outside_approved":
							outsideDir := t.TempDir()
							targetAbs = filepath.Join(outsideDir, "outside.data")
							testutil.FailErr(t, "seed outside target", os.WriteFile(targetAbs, op.seed(t, []byte("linked\n")), 0o644))
							if kind == "outside_approved" {
								h.tc.Files.ApprovedFileAccess = append(h.tc.Files.ApprovedFileAccess, pathgrant.Path{Path: outsideDir, Access: pathgrant.AccessRead, Tree: true})
							}
						case "dangling":
							targetAbs = h.path("missing.data")
						}
						testutil.FailErr(t, "create symlink", os.Symlink(targetAbs, h.path(op.linkName)))

						args := []string{op.cmd}
						if force {
							args = append(args, "-f")
						}
						args = append(args, op.linkName, op.otherName)
						r := h.run("", args...)

						// A link out of the project is followed under -f only once a person
						// approved reading the place it leads to.
						if force && kind == "outside_unapproved" {
							if r.err == nil || r.result.Status == 0 {
								t.Fatalf("%v succeeded unexpectedly for %s", args, sub)
							}
							if !h.absent(op.linkOut) {
								t.Fatalf("%v published %q for %s", args, op.linkOut, sub)
							}
							if _, lerr := os.Lstat(h.path(op.linkName)); lerr != nil {
								t.Fatalf("%v removed symlink %q on refusal: %v", args, op.linkName, lerr)
							}
							return
						}

						// The second ordinary operand must always be processed.
						if !h.absent(op.otherName) {
							t.Fatalf("%v did not remove second operand %q (err=%v stderr=%q)", args, op.otherName, r.err, r.stderr)
						}
						otherOutBytes, err := os.ReadFile(h.path(op.otherOut))
						testutil.FailErr(t, "read second operand output", err)
						op.checkOut(t, otherOutBytes, "other\n")

						if !force || kind == "dangling" {
							if r.result.Status == 0 {
								t.Fatalf("%v succeeded unexpectedly for %s; stderr=%q", args, sub, r.stderr)
							}
							if !h.absent(op.linkOut) {
								t.Fatalf("%v published %q for %s", args, op.linkOut, sub)
							}
							if _, lerr := os.Lstat(h.path(op.linkName)); lerr != nil {
								t.Fatalf("%v removed symlink %q on refusal: %v", args, op.linkName, lerr)
							}
							if !force && !strings.Contains(r.stderr, "symbolic link") {
								t.Fatalf("%v stderr = %q, want symbolic link message", args, r.stderr)
							}
							return
						}

						if r.err != nil || r.result.Status != 0 {
							t.Fatalf("%v failed for %s: status=%d err=%v stderr=%q", args, sub, r.result.Status, r.err, r.stderr)
						}
						if _, lerr := os.Lstat(h.path(op.linkName)); !os.IsNotExist(lerr) {
							t.Fatalf("%v left symlink %q behind: lstat err=%v", args, op.linkName, lerr)
						}
						linkOutBytes, err := os.ReadFile(h.path(op.linkOut))
						testutil.FailErr(t, "read link output", err)
						op.checkOut(t, linkOutBytes, "linked\n")
						if _, serr := os.Stat(targetAbs); serr != nil {
							t.Fatalf("%v removed symlink target %q: %v", args, targetAbs, serr)
						}
					})
				}
			}
		})
	}
}
