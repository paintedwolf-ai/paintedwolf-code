package navcapture_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// sharedParse is an analyzer that blocks each parse until released or canceled.
type sharedParse struct {
	started chan context.Context
	release chan struct{}
}

func (p *sharedParse) analyze(ctx context.Context, _ string, _ []byte) (navcapture.FileCapture, error) {
	p.started <- ctx
	select {
	case <-ctx.Done():
		return navcapture.FileCapture{}, ctx.Err()
	case <-p.release:
		return navcapture.FileCapture{
			Language: "go",
			Calls:    []navcapture.CaptureCall{{Name: "Target", Line: 2, StartByte: 26, EndByte: 32}},
		}, nil
	}
}

func TestSharedParseLivesUntilItsLastCallerLeaves(t *testing.T) {
	root := t.TempDir()
	manifest := diskManifest(t, root, "scope", 1)
	type call struct {
		cancel context.CancelFunc
		result chan navcapture.ReachResult
	}
	start := func(t *testing.T, idx *navcapture.CaptureIndex, parse *sharedParse) call {
		ctx, cancel := context.WithCancel(t.Context())
		c := call{cancel: cancel, result: make(chan navcapture.ReachResult, 1)}
		go func() {
			c.result <- lookup(idx, ctx, navcapture.ReachRequest{
				Manifest: manifest, Language: "go", TargetNames: []string{"Target"}, Analyzer: parse.analyze,
			})
		}()
		return c
	}
	// Any caller may leave first, the one that started the parse included.
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}} {
		for _, lastStays := range []bool{true, false} {
			t.Run(fmt.Sprintf("leave_%v_last_stays_%v", order, lastStays), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					idx := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
					parse := &sharedParse{started: make(chan context.Context, 4), release: make(chan struct{})}
					calls := make([]call, 0, len(order))
					for range order {
						calls = append(calls, start(t, idx, parse))
						synctest.Wait()
					}
					shared := <-parse.started
					leave := func(i int) {
						calls[i].cancel()
						if got := (<-calls[i].result).Coverage; got.Complete || got.PartialReason != "canceled" {
							t.Fatalf("caller %d left and got %+v", i, got)
						}
					}
					leave(order[0])
					leave(order[1])
					if shared.Err() != nil {
						t.Fatal("the parse stopped while a caller still waited for it")
					}
					last := calls[order[2]]
					defer last.cancel()
					if !lastStays {
						leave(order[2])
						synctest.Wait()
						if shared.Err() == nil {
							t.Fatal("the parse outlived its last caller")
						}
						last = start(t, idx, parse)
						defer last.cancel()
					}
					close(parse.release)
					if got := <-last.result; !got.Coverage.Complete || got.DistinctSites != 1 {
						t.Fatalf("remaining caller got %+v", got.Coverage)
					}
					want := int64(1)
					if !lastStays {
						want = 2
					}
					if got := idx.Stats().Parses; got != want {
						t.Fatalf("parses = %d, want %d", got, want)
					}
				})
			})
		}
	}
}

// Whoever joined a parse takes its outcome, a failure too, and does not start
// another.
func TestJoinedCallersShareAFailedParse(t *testing.T) {
	manifest := diskManifest(t, t.TempDir(), "scope", 1)
	synctest.Test(t, func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
		release := make(chan struct{})
		parses := 0
		req := targetReach(manifest, func(context.Context, string, []byte) (navcapture.FileCapture, error) {
			parses++
			<-release
			return navcapture.FileCapture{}, errors.New("syntax tree corrupt")
		})
		const callers = 2
		results := make(chan navcapture.ReachResult, callers)
		for range callers {
			go func() { results <- lookup(idx, t.Context(), req) }()
			synctest.Wait()
		}
		if joined := idx.Stats().Joins; joined != callers-1 {
			t.Fatalf("%d callers joined the parse, want %d", joined, callers-1)
		}
		close(release)
		for range callers {
			if got := (<-results).Coverage; got.Complete || got.PartialReason != "parse_failure" {
				t.Fatalf("a caller of the failed parse got %+v", got)
			}
		}
		if parses != 1 {
			t.Fatalf("parsed %d times, want once", parses)
		}
	})
}

// A file without an extension belongs to the language its content shows, and a
// page to that of its scripts too.
func TestReachFindsScriptsWithoutAnExtensionAndInPages(t *testing.T) {
	root := t.TempDir()
	var files []navcapture.PinnedFile
	for path, src := range map[string]string{
		"bin/run_job":    "#!/usr/bin/env python3\nhelper()\n",
		"web/index.html": "<html><body><script>\nhelper();\n</script></body></html>\n",
		"web/App.vue":    "<template><div/></template>\n<script lang=\"ts\">\nhelper();\n</script>\n",
	} {
		writeTestFile(t, root, path, src)
		files = append(files, pinDiskFile(t, "r1", root, path))
	}
	for language, want := range map[string]struct{ eligible, sites int }{
		"python": {eligible: 1, sites: 1}, "typescript": {eligible: 3, sites: 2},
	} {
		got := lookup(navcapture.NewCaptureIndex(nil, nil, 0, 0), t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{ScopeID: "scope", ViewID: "v", Revision: 1, Enumerated: true, Files: files},
			Language: language, TargetNames: []string{"helper"}, Analyzer: outlineCaptureAnalyzer,
		})
		if !got.Coverage.Complete || got.Coverage.EligibleFiles != want.eligible || got.DistinctSites != want.sites {
			t.Errorf("%s: %+v, rows %+v", language, got.Coverage, got.Rows)
		}
	}
	unknown := lookup(navcapture.NewCaptureIndex(nil, nil, 0, 0), t.Context(), navcapture.ReachRequest{
		Manifest: navcapture.CaptureManifest{Enumerated: true, Files: files}, TargetNames: []string{"helper"},
	}).Coverage
	if unknown.Complete || unknown.PartialReason != navcapture.ReasonUnsupportedLanguage {
		t.Errorf("no language: %+v", unknown)
	}
}
