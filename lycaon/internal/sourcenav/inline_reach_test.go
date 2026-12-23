package sourcenav_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

type checkedManifests struct {
	stubManifests
	allow func(context.Context, navcapture.CaptureManifest) bool
}

func (c checkedManifests) AllowReachSummary(ctx context.Context, m navcapture.CaptureManifest) bool {
	return c.allow(ctx, m)
}

// The same reads, writes and index give the same note however long the steps
// take, so a slow machine and a resumed turn see what a fast one saw.
func TestNoteFollowsFromFactsNotFromSpeed(t *testing.T) {
	warmGoGrammar(t)
	for _, policy := range []string{sourcenav.PolicyWriteCalls, sourcenav.PolicyAreaContext} {
		for _, published := range []bool{true, false} {
			for _, slow := range []string{"directory", "manifest", "source", "publication", "grant"} {
				t.Run(fmt.Sprintf("%s/published=%v/%s", policy, published, slow), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						fast := preparedNote(t, policy, published, "")
						if !fast.HasNote() || (fast.Note.Pointer != "") != published || fast.Note.DistinctSites != 1 || fast.Note.DistinctFiles != 1 {
							t.Fatalf("fast note: %+v", fast.Note)
						}
						if len(fast.Note.Summary) > sourcenav.MaxNoteBytes || strings.Contains(fast.Note.Summary, "caller/use.go") {
							t.Fatalf("unsafe summary: %q", fast.Note.Summary)
						}
						if got := preparedNote(t, policy, published, slow); got.Note != fast.Note {
							t.Fatalf("slow %s changed the note:\n%+v\n%+v", slow, got.Note, fast.Note)
						}
					})
				})
			}
		}
	}
}

func preparedNote(t *testing.T, policy string, published bool, slow string) sourcenav.PendingNote {
	t.Helper()
	step := func(name string) {
		if name == slow {
			time.Sleep(time.Hour)
		}
	}
	caller := []byte("package user\nfunc Use(){Run()}\n")
	digest := sha256.Sum256(caller)
	manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{{
		RootID: "a", Path: "caller/use.go", Size: int64(len(caller)), ContentDigest: hex.EncodeToString(digest[:]),
		ReadBytes: func(context.Context) ([]byte, error) { step("source"); return caller, nil },
	}}}
	provider := checkedManifests{
		stubManifests{manifest: manifest, ok: true, onCall: func(context.Context) { step("manifest") }},
		func(context.Context, navcapture.CaptureManifest) bool { step("grant"); return true },
	}
	publisher := reachPublisherFunc(func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
		step("publication")
		if !published {
			return sourcenav.PublishedReach{}
		}
		return sourcenav.PublishedReach{Path: "@output/reach/list.txt", Withdraw: func() {}}
	})
	svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), provider, publisher)
	svc.BeginTurn("s", "turn")
	defer svc.ClearSession("s")
	input := sourcenav.EvaluateInput{SessionID: "s", TurnID: "turn", CallerID: "coordinator"}
	if policy == sourcenav.PolicyWriteCalls {
		input.Observation.Writes = []guidance.SourceNavCommittedWrite{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package pkg\nfunc Run(){}\n")}}
	} else {
		input.Observation.AreaReads = []guidance.SourceNavAreaRead{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", Dir: "pkg", FirstLine: 1, LastLine: 2, Language: "go", DeclaredCallables: []string{"Run"},
			Directory: func(context.Context) guidance.SourceNavDirectory {
				step("directory")
				return guidance.SourceNavDirectory{Files: 3, Dirs: 1, Known: true}
			}}}
	}
	note, _ := svc.Prepare(t.Context(), input)
	svc.Settle(note, true, note.HasNote())
	synctest.Wait()
	return note
}

// A count that no list backs is shown only while its grant and its snapshot
// still hold, and never once the turn has ended.
func TestInlineCountNeedsItsOriginalGrant(t *testing.T) {
	warmGoGrammar(t)
	for _, policy := range []string{sourcenav.PolicyWriteCalls, sourcenav.PolicyAreaContext} {
		for _, mode := range []string{"revoked", "invalidated", "canceled"} {
			t.Run(policy+"/"+mode, func(t *testing.T) {
				captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
					{RootID: "a", Path: "caller/use.go", OverlayBytes: []byte("package user\nfunc Use(){Run()}\n")},
				}}
				provider := checkedManifests{stubManifests{manifest: manifest, ok: true}, func(_ context.Context, m navcapture.CaptureManifest) bool {
					if m.RootID != manifest.RootID || m.Revision != manifest.Revision {
						t.Fatal("lost original snapshot")
					}
					switch mode {
					case "invalidated":
						captures.InvalidateScope(m.ScopeID)
					case "canceled":
						cancel()
					}
					return mode != "revoked"
				}}
				svc := sourcenav.NewService(captures, provider, &stubPublisher{})
				svc.BeginTurn("s", "turn")
				defer svc.ClearSession("s")
				input := sourcenav.EvaluateInput{SessionID: "s", TurnID: "turn", CallerID: "coordinator"}
				if policy == sourcenav.PolicyWriteCalls {
					input.Observation.Writes = []guidance.SourceNavCommittedWrite{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package pkg\nfunc Run(){}\n")}}
				} else {
					input.Observation.AreaReads = []guidance.SourceNavAreaRead{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", Dir: "pkg", FirstLine: 1, LastLine: 2, Language: "go", DeclaredCallables: []string{"Run"}}}
				}
				if p, _ := svc.Prepare(ctx, input); p.HasNote() {
					t.Fatalf("unexpected note after %s: %+v", mode, p.Note)
				}
			})
		}
	}
}

func TestIndexingReservationsDoNotStartBeforeDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 32)
		ended := make(chan string, 32)
		provider := stubManifests{ok: true, manifest: navcapture.CaptureManifest{
			ScopeID: "project", RootID: "a", ViewID: "primary", IncompleteReason: "indexing",
			AwaitFirst: func(ctx context.Context) (navcapture.CaptureManifest, bool) {
				started <- "building"
				<-ctx.Done()
				ended <- "released"
				return navcapture.CaptureManifest{}, false
			},
		}}
		pub := &stubPublisher{pointer: "@output/reach/staged.txt", ok: true}
		svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), provider, pub)
		svc.BeginTurn("s", "turn")
		prepare := func(dir string) sourcenav.PendingNote {
			p, _ := svc.Prepare(t.Context(), sourcenav.EvaluateInput{SessionID: "s", TurnID: "turn", CallerID: "coordinator", Observation: guidance.SourceNavObservation{
				AreaReads: []guidance.SourceNavAreaRead{{RootID: "a", ViewID: "primary", Path: dir + "/core.go", Dir: dir, FirstLine: 1, LastLine: 2, Language: "go", DeclaredCallables: []string{"Run"}}},
			}})
			return p
		}
		const limit = 8
		prepared := make(chan sourcenav.PendingNote, limit+1)
		for i := 0; i <= limit; i++ {
			go func() { prepared <- prepare(string(rune('a' + i))) }()
		}
		synctest.Wait()
		var held []sourcenav.PendingNote
		for i := 0; i <= limit; i++ {
			p := <-prepared
			if p.HasNote() {
				held = append(held, p)
			}
		}
		if len(held) != limit || len(started) != 0 {
			t.Fatalf("reserved=%d started=%d", len(held), len(started))
		}
		svc.Settle(held[0], true, false)
		held[0] = prepare("replacement")
		if held[0].Note.Pointer == "" {
			t.Fatal("discarded result retained its slot")
		}
		for _, p := range held {
			svc.Settle(p, true, true)
		}
		synctest.Wait()
		if len(started) != limit || prepare("overflow").HasNote() {
			t.Fatal("indexing did not track actual admitted subscriptions")
		}
		svc.ClearSession("s")
		synctest.Wait()
		if len(ended) != limit {
			t.Fatalf("remaining subscriptions after clear: %d", limit-len(ended))
		}
		svc.BeginTurn("s", "turn")
		for i := 0; i < limit; i++ {
			if !prepare(string(rune('a' + i))).HasNote() {
				t.Fatal("reopened session inherited old reservations")
			}
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if prepare("overflow").HasNote() || len(started) != limit {
			t.Fatal("a claim ended without its note, session or scope ending")
		}
		svc.ClearSession("s")
	})
}
