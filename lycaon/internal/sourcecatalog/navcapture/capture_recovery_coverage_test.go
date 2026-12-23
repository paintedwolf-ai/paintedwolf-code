package navcapture_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repomap"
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
	src := []byte("package p\nfunc caller() { Target() }\n")
	if err := os.WriteFile(filepath.Join(root, "a.go"), src, 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}
	manifest := buildSingleGoManifest(t, root, "scope-shared-parse", "a.go", src)
	type call struct {
		cancel context.CancelFunc
		result chan navcapture.ReachResult
	}
	start := func(t *testing.T, idx *navcapture.CaptureIndex, parse *sharedParse) call {
		ctx, cancel := context.WithCancel(t.Context())
		c := call{cancel: cancel, result: make(chan navcapture.ReachResult, 1)}
		go func() {
			c.result <- idx.LookupReach(ctx, navcapture.ReachRequest{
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

func TestSingleFlightWaiterNeverRetriesAfterScopeRevocation(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
	root := t.TempDir()
	src := []byte("package p\nfunc caller() { Target() }\n")
	if err := os.WriteFile(filepath.Join(root, "a.go"), src, 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}

	ownerStarted := make(chan struct{})
	ownerRelease := make(chan struct{})
	var parseCalls atomic.Int32
	analyzer := func(ctx context.Context, _ string, _ []byte) (navcapture.FileCapture, error) {
		parseCalls.Add(1)
		close(ownerStarted)
		<-ownerRelease
		return navcapture.FileCapture{}, context.DeadlineExceeded
	}

	scope := "scope-revoked-no-retry"
	manifest := buildSingleGoManifest(t, root, scope, "a.go", src)
	ownerDone := make(chan navcapture.ReachResult, 1)
	go func() {
		ownerDone <- idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    manifest,
			Language:    "go",
			TargetNames: []string{"Target"},
			Analyzer:    analyzer,
		})
	}()

	<-ownerStarted
	waiterDone := make(chan navcapture.ReachResult, 1)
	go func() {
		waiterDone <- idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    manifest,
			Language:    "go",
			TargetNames: []string{"Target"},
			Analyzer:    analyzer,
		})
	}()

	// Wait until waiter joins the active flight, then revoke the scope.
	deadline := time.Now().Add(2 * time.Second)
	for idx.Stats().Joins == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	idx.InvalidateScope(scope)
	close(ownerRelease)

	<-ownerDone
	waiterRes := <-waiterDone
	if waiterRes.Coverage.Complete || waiterRes.Coverage.PartialReason != "scope_invalidated" {
		t.Fatalf("revoked waiter must report scope_invalidated, got %+v", waiterRes.Coverage)
	}
	if parseCalls.Load() != 1 {
		t.Fatalf("revoked waiter must never retry: parseCalls=%d, want 1", parseCalls.Load())
	}
}

func TestReachDistinguishesParseDeadlineMissingStaleAndCappedOutcomes(t *testing.T) {
	root := t.TempDir()
	src := []byte("package p\nfunc caller() { Target() }\n")
	if err := os.WriteFile(filepath.Join(root, "a.go"), src, 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}

	t.Run("parse_failure_from_analyzer_error", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 16, 1<<20)
		res := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    buildSingleGoManifest(t, root, "s-parse", "a.go", src),
			Language:    "go",
			TargetNames: []string{"Target"},
			Analyzer: func(context.Context, string, []byte) (navcapture.FileCapture, error) {
				return navcapture.FileCapture{}, errors.New("syntax tree corrupt")
			},
		})
		if res.Coverage.Complete || res.Coverage.PartialReason != "parse_failure" {
			t.Fatalf("analyzer error must map to parse_failure, got %+v", res.Coverage)
		}
	})

	t.Run("deadline_exceeded_distinct_from_canceled", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 16, 1<<20)
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		res := idx.LookupReach(ctx, navcapture.ReachRequest{
			Manifest:    buildSingleGoManifest(t, root, "s-deadline", "a.go", src),
			Language:    "go",
			TargetNames: []string{"Target"},
			Analyzer: func(c context.Context, _ string, _ []byte) (navcapture.FileCapture, error) {
				return navcapture.FileCapture{}, c.Err()
			},
		})
		if res.Coverage.Complete || res.Coverage.PartialReason != "deadline_exceeded" {
			t.Fatalf("expired deadline must map to deadline_exceeded, got %+v", res.Coverage)
		}
	})

	t.Run("size_cap_and_missing_pin_and_stale_pin", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 16, 1<<20)
		capped := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:     buildSingleGoManifest(t, root, "s-cap", "a.go", src),
			Language:     "go",
			TargetNames:  []string{"Target"},
			MaxFileBytes: 4,
			Analyzer: func(context.Context, string, []byte) (navcapture.FileCapture, error) {
				return navcapture.FileCapture{}, nil
			},
		})
		if capped.Coverage.Complete || capped.Coverage.PartialReason != "size_cap" {
			t.Fatalf("oversized file must map to size_cap, got %+v", capped.Coverage)
		}

		stale := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{
				ScopeID: "s-stale", ViewID: "primary", Revision: 1, Enumerated: true,
				Files: []navcapture.PinnedFile{{
					RootID: "r1", RootPath: root, Path: "a.go",
					ContentDigest: "0000000000000000000000000000000000000000000000000000000000000000",
					OverlayBytes:  src,
				}},
			},
			Language:    "go",
			TargetNames: []string{"Target"},
			Analyzer: func(context.Context, string, []byte) (navcapture.FileCapture, error) {
				return navcapture.FileCapture{}, nil
			},
		})
		if stale.Coverage.Complete || stale.Coverage.PartialReason != "stale_pin" {
			t.Fatalf("mismatched overlay digest must map to stale_pin, got %+v", stale.Coverage)
		}
	})
}

func TestReachExtensionlessEmbeddedAndUnsupportedCoverage(t *testing.T) {
	repomapAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		out := repomap.TagsFromBytes(ctx, path, src)
		if out.Failure != nil {
			return navcapture.FileCapture{Language: out.Language, ParseFailed: true, ParseIncomplete: out.Failure.Incomplete(), FailureReason: out.Failure.Reason}, nil
		}
		fc := navcapture.FileCapture{Language: out.Language}
		for _, d := range out.Definitions {
			fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{Kind: d.Kind, Name: d.Name, NameLine: d.NameLine, FirstLine: d.FirstLine, LastLine: d.LastLine, StartByte: d.StartByte, EndByte: d.EndByte})
		}
		for _, c := range out.Calls {
			fc.Calls = append(fc.Calls, navcapture.CaptureCall{Name: c.Name, Line: c.Line, StartByte: c.StartByte, EndByte: c.EndByte})
		}
		return fc, nil
	}

	t.Run("extensionless_shebang_detected_and_unknown_never_complete_zero", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 32, 2<<20)
		pyScript := []byte("#!/usr/bin/env python3\nhelper()\n")
		res := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{
				ScopeID: "s-extless", ViewID: "primary", Revision: 1, Enumerated: true,
				Files: []navcapture.PinnedFile{{
					RootID: "r1", Path: "bin/run_job", OverlayBytes: pyScript,
				}},
			},
			Language:    "python",
			TargetNames: []string{"helper"},
			Analyzer:    repomapAnalyzer,
		})
		if !res.Coverage.Complete || res.DistinctSites != 1 {
			t.Fatalf("extensionless python shebang must be matched: cov=%+v rows=%+v", res.Coverage, res.Rows)
		}

		// Unknown eligibility (unpinned extensionless file on disk) must NOT become a complete zero.
		unpinned := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{
				ScopeID: "s-extless-unpinned", ViewID: "primary", Revision: 1, Enumerated: true,
				Files: []navcapture.PinnedFile{{
					RootID: "r1", Path: "bin/unknown_tool", Size: 64,
				}},
			},
			Language:    "python",
			TargetNames: []string{"helper"},
			Analyzer:    repomapAnalyzer,
		})
		if unpinned.Coverage.Complete || unpinned.Coverage.SkippedFiles != 1 || unpinned.Coverage.PartialReason != "missing_pin" {
			t.Fatalf("unpinned extensionless file must stay partial, never complete zero: %+v", unpinned.Coverage)
		}
	})

	t.Run("embedded_html_and_vue_scripts_match_js_ts_family", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 32, 2<<20)
		htmlSrc := []byte("<html><body><script>\nlaunchWorker();\n</script></body></html>\n")
		vueSrc := []byte("<template><div/></template>\n<script lang=\"ts\">\nlaunchWorker();\n</script>\n")
		res := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{
				ScopeID: "s-embedded", ViewID: "primary", Revision: 1, Enumerated: true,
				Files: []navcapture.PinnedFile{
					{RootID: "r1", Path: "web/index.html", OverlayBytes: htmlSrc},
					{RootID: "r1", Path: "web/App.vue", OverlayBytes: vueSrc},
				},
			},
			Language:    "typescript",
			TargetNames: []string{"launchWorker"},
			Analyzer:    repomapAnalyzer,
		})
		if !res.Coverage.Complete || res.DistinctFiles != 2 || res.DistinctSites != 2 {
			t.Fatalf("embedded HTML/Vue scripts must match js_ts reach: cov=%+v rows=%+v", res.Coverage, res.Rows)
		}

		// Negative control: unrelated family excludes HTML/Vue.
		pyRes := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest: navcapture.CaptureManifest{
				ScopeID: "s-embedded-neg", ViewID: "primary", Revision: 1, Enumerated: true,
				Files: []navcapture.PinnedFile{
					{RootID: "r1", Path: "web/index.html", OverlayBytes: htmlSrc},
				},
			},
			Language:    "python",
			TargetNames: []string{"launchWorker"},
			Analyzer:    repomapAnalyzer,
		})
		if pyRes.Coverage.ExcludedFamilyFiles != 1 || pyRes.DistinctSites != 0 {
			t.Fatalf("HTML must be excluded for python family: cov=%+v", pyRes.Coverage)
		}
	})

	t.Run("unsupported_role_and_language_never_complete", func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 16, 1<<20)
		manifest := navcapture.CaptureManifest{ScopeID: "s-unsup", ViewID: "primary", Revision: 1, Enumerated: true}

		badRole := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    manifest,
			Language:    "go",
			Role:        navcapture.ReachRole("unsupported.custom"),
			TargetNames: []string{"Target"},
		})
		if badRole.Coverage.Complete || badRole.Coverage.PartialReason != "unsupported_role" {
			t.Fatalf("unsupported role must never report complete: %+v", badRole.Coverage)
		}

		badLang := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    manifest,
			Language:    "",
			Role:        navcapture.ReachRoleDefinition,
			TargetNames: []string{"Target"},
		})
		if badLang.Coverage.Complete || badLang.Coverage.PartialReason != "unsupported_language" {
			t.Fatalf("empty/unsupported language must never report complete: %+v", badLang.Coverage)
		}

		// Definition role labels name-only evidence explicitly.
		defRes := idx.LookupReach(t.Context(), navcapture.ReachRequest{
			Manifest:    manifest,
			Language:    "go",
			Role:        navcapture.ReachRoleDefinition,
			TargetNames: []string{"Target"},
		})
		if defRes.Ambiguity.MatchCriterion != "same_name_definitions" {
			t.Fatalf("MatchCriterion=%q, want same_name_definitions", defRes.Ambiguity.MatchCriterion)
		}
	})
}

func buildSingleGoManifest(t *testing.T, root, scope, rel string, src []byte) navcapture.CaptureManifest {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Stat(full)
	if err != nil {
		t.Fatalf("stat %s: %v", full, err)
	}
	return navcapture.CaptureManifest{
		RootPath:   root,
		ScopeID:    scope,
		RootID:     "r1",
		ViewID:     "primary",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{{
			RootID:   "r1",
			RootPath: root,
			Path:     rel,
			Size:     int64(len(src)),
			Version:  fspath.ObserveFile(info),
			ReadBytes: func(ctx context.Context) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return os.ReadFile(full)
			},
		}},
	}
}
