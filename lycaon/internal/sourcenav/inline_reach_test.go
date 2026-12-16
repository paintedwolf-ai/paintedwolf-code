package sourcenav_test

import (
	"context"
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

func TestReachInlineAfterSlowPublication(t *testing.T) {
	warmGoGrammar(t)
	for _, policy := range []string{sourcenav.PolicyWriteCalls, sourcenav.PolicyAreaContext} {
		for _, mode := range []string{"timely", "late", "revoked", "invalidated", "parent-expired", "no-match"} {
			t.Run(policy+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
					manifest := navcapture.CaptureManifest{ScopeID: "project", RootID: "a", ViewID: "primary", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
						{RootID: "a", Path: "caller/use.go", OverlayBytes: []byte("package user\nfunc Use(){Run()}\n")},
					}}
					if mode == "no-match" {
						manifest.Files = nil
						manifest.Enumerated = false
						manifest.IncompleteReason = "indexing"
					}
					advanced := make(chan bool, 1)
					if mode == "timely" {
						manifest.Enumerated = false
						manifest.IncompleteReason = "indexing"
						manifest.AwaitFirst = func(ctx context.Context) (navcapture.CaptureManifest, bool) {
							return navcapture.CaptureManifest{}, false
						}
					}
					checks := 0
					provider := checkedManifests{stubManifests{manifest: manifest, ok: true}, func(ctx context.Context, m navcapture.CaptureManifest) bool {
						checks++
						if ctx.Err() != nil || m.RootID != manifest.RootID || m.Revision != manifest.Revision {
							t.Fatal("lost original snapshot")
						}
						if mode == "invalidated" {
							captures.InvalidateScope(m.ScopeID)
						}
						return mode != "revoked"
					}}
					const path = "@output/reach/only-if-ready.txt"
					withdrawn := make(chan struct{})
					release := make(chan struct{})
					parent, cancel := context.WithCancel(t.Context())
					defer cancel()
					started := time.Now()
					called := make(chan context.Context, 1)
					pub := reachPublisherFunc(func(ctx context.Context, _ sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
						called <- ctx
						if mode == "parent-expired" {
							cancel()
						}
						if mode != "timely" {
							<-ctx.Done()
							<-release
						}
						return sourcenav.PublishedReach{Path: path, Withdraw: func() { close(withdrawn) }, Advance: func(ctx context.Context, _ string) bool {
							advanced <- ctx.Err() == nil
							return true
						}}
					})
					svc := sourcenav.NewService(captures, provider, pub)
					defer svc.ClearSession("s")
					input := sourcenav.EvaluateInput{SessionID: "s", TurnID: "turn", CallerID: "coordinator"}
					if policy == sourcenav.PolicyWriteCalls {
						input.Observation.Writes = []guidance.SourceNavCommittedWrite{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", BeforeAbsent: true, AfterRevision: "after", AfterBytes: []byte("package pkg\nfunc Run(){}\n")}}
					} else {
						input.Observation.AreaReads = []guidance.SourceNavAreaRead{{RootID: "a", ViewID: "primary", Path: "pkg/core.go", Dir: "pkg", FirstLine: 1, LastLine: 2, Language: "go", DeclaredCallables: []string{"Run"}}}
					}
					p, _ := svc.Prepare(parent, input)
					// A late publisher is still gated. Foreground delivery must have
					// stopped waiting before release and the canceled generation must
					// be withdrawn when that publisher finally returns.
					synctest.Wait()
					select {
					case publication := <-called:
						deadline, ok := publication.Deadline()
						budget := deadline.Sub(started)
						if !ok || budget <= 0 || budget > sourcenav.DefaultForegroundBudget || (mode == "no-match") != (budget == sourcenav.DefaultForegroundBudget) {
							t.Errorf("invalid publication allowance %s", budget)
						}
						if (parent.Err() != nil) != (mode == "parent-expired") || (mode != "timely" && publication.Err() == nil) {
							t.Errorf("unexpected parent %v or publication %v cancellation", parent.Err(), publication.Err())
						}
					default:
						t.Error("did not exercise publication")
					}
					close(release)
					synctest.Wait()
					svc.Settle(p, true, p.HasNote())
					if mode == "timely" {
						synctest.Wait()
						select {
						case active := <-advanced:
							if !active {
								t.Fatal("short publication deadline canceled accepted subscription")
							}
						default:
							t.Fatal("accepted subscriber never ran")
						}
						if p.Note.Pointer != path || !strings.Contains(p.Note.Summary, path) {
							t.Fatalf("lost timely selector: %+v", p.Note)
						}
						return
					}
					select {
					case <-withdrawn:
					default:
						t.Fatal("late generation retained")
					}
					if mode == "late" {
						if checks != 1 || !p.HasNote() || p.Note.Policy != policy || p.Note.DistinctSites != 1 || p.Note.DistinctFiles != 1 || p.Note.Pointer != "" || strings.Contains(p.Note.Summary, path) || strings.Contains(p.Note.Summary, "caller/use.go") || len(p.Note.Summary) > sourcenav.MaxNoteBytes {
							t.Fatalf("unsafe fallback: %+v checks=%d", p.Note, checks)
						}
					} else if p.HasNote() {
						t.Fatalf("unexpected note after %s: %+v", mode, p.Note)
					}
				})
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
		for i := 0; i < limit; i++ {
			if !prepare(string(rune('a' + i))).HasNote() {
				t.Fatal("reopened session inherited old reservations")
			}
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if !prepare("after-expiry").HasNote() || len(started) != limit {
			t.Fatal("unsettled claims did not expire cleanly")
		}
		svc.ClearSession("s")
	})
}
