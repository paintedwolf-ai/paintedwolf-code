package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

const externalURL = "https://example.test/inv-external"

func requireExternal(t *testing.T, when string, got CustodyAssessment) {
	t.Helper()
	if !got.Found || !got.ExternalUntrusted || !slices.Contains(got.SourceURLs, externalURL) {
		t.Fatalf("%s: external content is not known as such: %+v", when, got)
	}
}

// From the moment an external result is visible, at every step after that, after
// a restart at any of them and after an edit by hand, a reader learns where it
// came from, and an edited file is never taken for an exact copy, whatever its
// size and times say. That holds too
// when an earlier local export left its record at the same path.
func TestVisibleExternalResultAlwaysNamesItsOrigin(t *testing.T) {
	const dest = "page.txt"
	for _, reused := range []bool{false, true} {
		for _, crash := range append([]string{""}, exportStages...) {
			for _, editFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("crash=%s reused=%t edited before recovery=%t", crash, reused, editFirst), func(t *testing.T) {
					f := newExportFixture(t)
					pub := f.publisher(4096)
					if reused {
						local := f.request("inv-local", dest, "external content")
						local.Origin = OriginInput{Custody: CustodyLocal, ExactMappingValid: true}
						_, err := pub.Publish(t.Context(), local)
						testutil.FailErr(t, "earlier export", err)
						testutil.FailErr(t, "delete the earlier export", os.Remove(filepath.Join(f.at.scratch, dest)))
					}
					check := func(when string, edited bool) {
						t.Helper()
						if _, there := f.saved(dest); !there {
							return
						}
						got := f.inspect(dest)
						requireExternal(t, when, got)
						if got.Mutated != edited || got.ExactMappingValid == edited {
							t.Fatalf("%s: edited=%t, assessed as %+v", when, edited, got)
						}
					}
					pub.reached = func(stage string) { check(stage, false) }
					req := f.request("inv-external", dest, "external content")
					if crash == "" {
						_, err := pub.Publish(t.Context(), req)
						testutil.FailErr(t, "export", err)
					} else {
						f.publishUntilCrash(pub, req, crash)
					}
					pub.reached = nil
					if _, there := f.saved(dest); there {
						later := time.Now().Add(time.Hour)
						testutil.FailErr(t, "touch the file", os.Chtimes(filepath.Join(f.at.scratch, dest), later, later))
						check("after a touch", false)
					}
					_, visible := f.saved(dest)
					edited := editFirst && visible
					if edited {
						f.editKeepingSizeAndTimes(dest)
					}
					check("before recovery", edited)
					f.recoverSession(pub, allowRecovery)
					check("after recovery", edited)
					if visible && !edited {
						f.editKeepingSizeAndTimes(dest)
					}
					if visible {
						check("after a later edit", true)
					}
				})
			}
		}
	}
}

// An export that settles between the two reads of an inspection is still seen.
func TestInspectionDuringSettlementFindsTheOrigin(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(4096)
	f.publishUntilCrash(pub, f.request("inv-external", "page.txt", "external content"), "after_rename")
	settled := false
	store := ProvenanceStore{intentsRead: func() {
		settled = true
		f.recoverSession(pub, allowRecovery)
	}}
	got, err := store.Inspect(f.at.meta, f.at.scratch, testSession, "page.txt")
	testutil.FailErr(t, "inspect", err)
	requireExternal(t, "while it settles", got)
	if !settled || len(f.intents()) != 0 {
		t.Fatalf("the export did not settle during the inspection: settled=%t intents=%v", settled, f.intents())
	}
}

// A record that cannot be read is an error to whoever needs it: no producer
// runs again and no origin is guessed.
func TestUnreadableRecordsAreErrors(t *testing.T) {
	for name, content := range map[string][]byte{
		"broken":    []byte("{"),
		"too large": append([]byte(`{"session_id":"`), append(make([]byte, maxRecordBytes), `"}`...)...),
	} {
		t.Run(name, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(4096)
			req := f.request("inv-external", "page.txt", "external content")
			f.publishUntilCrash(pub, req, "after_rename")
			intent := filepath.Join(f.at.meta, intentsSubdir, f.intents()[0])
			testutil.FailErr(t, "damage the intent", os.WriteFile(intent, content, 0o600))
			if _, err := pub.Provenance.Inspect(f.at.meta, f.at.scratch, testSession, "page.txt"); !errors.Is(err, errRecordUnreadable) {
				t.Fatalf("inspect = %v, want an unreadable record", err)
			}
			if _, err := pub.Publish(t.Context(), req); !errors.Is(err, errRecordUnreadable) || f.produced.Load() != 1 {
				t.Fatalf("repeated call = %v, producer ran %d times", err, f.produced.Load())
			}
			// Other files and calls do not depend on it.
			_, err := pub.Publish(t.Context(), f.request("inv-next", "next.txt", "next"))
			testutil.FailErr(t, "another export", err)
			if got := f.inspect("next.txt"); !got.Found || got.Mutated {
				t.Fatalf("another export's origin = %+v", got)
			}
			f.recoverSession(pub, allowRecovery)
			if len(f.intents()) != 1 {
				t.Fatalf("recovery discarded the unreadable intent: %v", f.intents())
			}
		})
	}
}

// Records of one export are not readable from another session, and no record
// may live inside the folder the session can write.
func TestExportRecordsStayPrivateToTheirSession(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(4096)
	_, err := pub.Publish(t.Context(), f.request("inv", "out.txt", "content"))
	testutil.FailErr(t, "export", err)
	if _, err := pub.Provenance.Inspect(f.at.meta, f.at.scratch, "sess-other", "out.txt"); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("cross-session inspect = %v", err)
	}
	inside := f.request("inv-inside", "inside.txt", "content")
	inside.HostMetaRoot = filepath.Join(f.at.scratch, ".meta")
	if _, err := pub.Publish(t.Context(), inside); !errors.Is(err, ErrHostMetaUnavailable) {
		t.Fatalf("records inside scratch = %v", err)
	}
}

// A copy keeps exact source mapping only when its bytes are the source's.
func TestDerivedCopyKeepsCustody(t *testing.T) {
	src := OriginRecord{RelPath: "a", SHA256: "digest", Bytes: 12, Custody: CustodyMixed, ExternalUntrusted: true, ExactMappingValid: true}
	exact := DeriveFromCopy(src, "b", true, src.EntryIdentity, src.SHA256, src.Bytes)
	if !exact.ExactMappingValid || !exact.ExternalUntrusted {
		t.Fatalf("exact copy = %+v", exact)
	}
	changed := DeriveFromCopy(src, "c", false, src.EntryIdentity, "other", 9)
	if changed.ExactMappingValid || !changed.ExternalUntrusted || changed.Custody != CustodyMixed {
		t.Fatalf("changed copy = %+v", changed)
	}
}

// Both disposal operations remove a session's exported copies together with its
// host-private export records (intents, provenance and write-once outcomes),
// keep every other session's records, and the records never sit under a folder
// the agent can address.
func TestSessionDisposalRemovesExportCopiesAndRecords(t *testing.T) {
	for name, dispose := range map[string]func(*scratch.Folders, ...string) error{
		"remove scratch": (*scratch.Folders).RemoveScratch,
		"remove session": (*scratch.Folders).Remove,
	} {
		t.Run(name, func(t *testing.T) {
			folders := scratch.New(t.TempDir())
			dirs := map[string]scratch.Directories{}
			outcomes := map[string]FileOutcomes{}
			for _, session := range []string{"sess-gone", "sess-kept"} {
				d, err := folders.Ensure(session)
				testutil.FailErr(t, "Ensure "+session, err)
				dirs[session] = d
				for _, visible := range []string{d.Scratch, d.Output} {
					if rel, err := filepath.Rel(visible, d.ExportMeta); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						t.Fatalf("export records %q sit under agent folder %q", d.ExportMeta, visible)
					}
				}
				outcomes[session] = FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return d.ExportMeta, nil }}
				pub := &Publisher{Outcomes: outcomes[session]}
				for inv, dest := range map[string]string{"inv-saved": "saved.txt", "inv-refused": "missing/refused.txt"} {
					_, err := pub.Publish(t.Context(), ServiceRequest{
						SessionID:      session,
						InvocationID:   inv,
						ScratchRoot:    d.Scratch,
						HostMetaRoot:   d.ExportMeta,
						Destination:    dest,
						AuthorizeWrite: allowWrite,
						Origin:         OriginInput{Custody: CustodyExternal, ExactMappingValid: true},
						Frame: func(limit int64) (FramedPayload, error) {
							return FrameText([]byte("ephemeral"), limit, false, nil)
						},
					})
					if (err == nil) != (inv == "inv-saved") {
						t.Fatalf("%s %s: publish err = %v", session, inv, err)
					}
				}
			}

			testutil.FailErr(t, name, dispose(folders, "sess-gone"))
			for _, gone := range []string{dirs["sess-gone"].Scratch, dirs["sess-gone"].ExportMeta} {
				if _, err := os.Lstat(gone); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s left %q behind: %v", name, gone, err)
				}
			}
			for _, inv := range []string{"inv-saved", "inv-refused"} {
				if _, found, err := outcomes["sess-kept"].LookupExportOutcome(t.Context(), "sess-kept", inv); err != nil || !found {
					t.Fatalf("%s removed another session's outcome %s: found=%t err=%v", name, inv, found, err)
				}
			}
			if _, err := os.Stat(filepath.Join(dirs["sess-kept"].Scratch, "saved.txt")); err != nil {
				t.Fatalf("%s removed another session's copy: %v", name, err)
			}
		})
	}
}
