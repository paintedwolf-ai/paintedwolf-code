package scratchexport

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

// From the moment an external result is visible, at every step after that and
// after a restart at any of them, a reader learns where it came from. That holds
// too when an earlier local export left its record at the same path.
func TestVisibleExternalResultAlwaysNamesItsOrigin(t *testing.T) {
	const dest = "page.txt"
	for _, reused := range []bool{false, true} {
		for _, crash := range append([]string{""}, exportStages...) {
			t.Run(crash+map[bool]string{true: " at a reused path"}[reused], func(t *testing.T) {
				f := newExportFixture(t)
				pub := f.publisher(4096)
				if reused {
					local := f.request("inv-local", dest, "external content")
					local.Origin = OriginInput{Custody: CustodyLocal, ExactMappingValid: true}
					_, err := pub.Publish(t.Context(), local)
					testutil.FailErr(t, "earlier export", err)
					testutil.FailErr(t, "delete the earlier export", os.Remove(filepath.Join(f.at.scratch, dest)))
				}
				checkVisible := func(when string) {
					if _, there := f.saved(dest); there {
						requireExternal(t, when, f.inspect(dest))
					}
				}
				pub.reached = checkVisible
				req := f.request("inv-external", dest, "external content")
				if crash == "" {
					_, err := pub.Publish(t.Context(), req)
					testutil.FailErr(t, "export", err)
				} else {
					f.publishUntilCrash(pub, req, crash)
				}
				checkVisible("before recovery")
				f.recoverSession(pub, allowRecovery)
				checkVisible("after recovery")
				if _, there := f.saved(dest); there {
					if got := f.inspect(dest); got.Mutated || !got.ExactMappingValid {
						t.Fatalf("untouched result = %+v", got)
					}
					f.put(dest, "edited by hand")
					got := f.inspect(dest)
					requireExternal(t, "after an edit", got)
					if !got.Mutated || got.ExactMappingValid {
						t.Fatalf("edited result = %+v", got)
					}
				}
			})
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
	got, err := store.Inspect(f.at.meta, f.at.scratch, testSession, "page.txt", true)
	testutil.FailErr(t, "inspect", err)
	requireExternal(t, "while it settles", got)
	if !settled || len(f.intents()) != 0 {
		t.Fatalf("the export did not settle during the inspection: settled=%t intents=%v", settled, f.intents())
	}
}

// A file edited before its export settled keeps its external origin, whether
// or not another export's record is at the path.
func TestEditedBeforeSettlementKeepsExternalOrigin(t *testing.T) {
	for _, crash := range []string{"after_rename", "after_published_intent"} {
		t.Run(crash, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(4096)
			f.publishUntilCrash(pub, f.request("inv-external", "page.txt", "external content"), crash)
			f.put("page.txt", "edited by hand")
			requireExternal(t, "before recovery", f.inspect("page.txt"))
			f.recoverSession(pub, allowRecovery)
			got := f.inspect("page.txt")
			requireExternal(t, "after recovery", got)
			if !got.Mutated || got.ExactMappingValid {
				t.Fatalf("edited result = %+v", got)
			}
		})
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
			if _, err := pub.Provenance.Inspect(f.at.meta, f.at.scratch, testSession, "page.txt", true); !errors.Is(err, errRecordUnreadable) {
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
	if _, err := pub.Provenance.Inspect(f.at.meta, f.at.scratch, "sess-other", "out.txt", true); !errors.Is(err, ErrSessionMismatch) {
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
	src := OriginRecord{RelPath: "a", SHA256: "digest", Bytes: 12, Custody: CustodyMixed, ExternalUntrusted: true, ExactMappingValid: true, Ranges: []RangeProvenance{{Custody: CustodyExternal, ExactMapping: true}}}
	exact := DeriveFromCopy(src, "b", true, src.FileVersion, src.SHA256, src.Bytes)
	if !exact.ExactMappingValid || !exact.ExternalUntrusted {
		t.Fatalf("exact copy = %+v", exact)
	}
	changed := DeriveFromCopy(src, "c", false, src.FileVersion, "other", 9)
	if changed.ExactMappingValid || !changed.ExternalUntrusted || changed.Custody != CustodyMixed || changed.Ranges[0].ExactMapping {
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
