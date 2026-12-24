package repoinfo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

type unreadIndex struct{ repositoryIndex }

func (unreadIndex) IndexStatus(context.Context, string, sourcecatalog.Root) (sourcecatalog.TreeStatus, error) {
	return sourcecatalog.TreeStatus{}, errors.New("index state unread")
}

// An index that could not be read may have moved, so the summary is measured
// again, whichever reader found out. A fresh summary keeps its pacing.
func TestUnreadIndexIsMeasuredAgain(t *testing.T) {
	registered := func(context.Context, string) (CatalogRoot, bool, error) {
		return CatalogRoot{ProjectID: "p", RootID: "r"}, true, nil
	}
	unregistered := func(context.Context, string) (CatalogRoot, bool, error) {
		return CatalogRoot{}, false, errors.New("project registry unread")
	}
	readers := map[string]func(*fileProvider, string){
		"change": func(p *fileProvider, dir string) { p.Changed(t.Context(), dir) },
		"read": func(p *fileProvider, dir string) {
			brief, err := p.Brief(t.Context(), dir)
			testutil.FailErr(t, "read summary", err)
			if Current(brief) {
				t.Error("a summary with an unread index claims to be current")
			}
		},
	}
	for source, resolve := range map[string]CatalogRootResolver{"index": registered, "registry": unregistered} {
		for reader, notice := range readers {
			for age, want := range map[time.Duration]uint64{0: 0, 2 * briefRevalidateAfter: 1} {
				t.Run(source+"/"+reader+"/"+age.String(), func(t *testing.T) {
					p := newProviderWithAnalyze(func(context.Context, string) (*Brief, error) { return &Brief{}, nil })
					p.catalog, p.resolveCatalogRoot = unreadIndex{}, resolve
					t.Cleanup(func() { _ = p.Close() })
					dir := t.TempDir()
					p.store(dir, &Brief{Materialized: true, Generation: 1, GeneratedAt: time.Now().Add(-age)})
					notice(p, dir)
					if got := p.Epoch(); got != want {
						t.Fatalf("measurements started = %d, want %d", got, want)
					}
				})
			}
		}
	}
}

// While the failure lasts, one analysis answers every reader. A change starts
// the next, and so does an index that reads again.
func TestLastingFailureStartsOneAnalysisPerChange(t *testing.T) {
	for name, stored := range map[string]*Brief{"never measured": nil, "old summary": {Materialized: true, Generation: 1, GeneratedAt: time.Now().Add(-2 * briefRevalidateAfter)}} {
		t.Run(name, func(t *testing.T) {
			p := newProviderWithAnalyze(func(context.Context, string) (*Brief, error) { return nil, errors.New("analysis failed") })
			registry := errors.New("project registry unread")
			p.catalog = generationIndex(2)
			p.resolveCatalogRoot = func(context.Context, string) (CatalogRoot, bool, error) {
				return CatalogRoot{ProjectID: "p", RootID: "r"}, true, registry
			}
			t.Cleanup(func() { _ = p.Close() })
			dir := t.TempDir()
			if stored != nil {
				p.store(dir, stored)
			}
			readers := func(step string, want uint64) {
				t.Helper()
				for range 5 {
					_, err := p.Brief(t.Context(), dir)
					testutil.FailErr(t, "read summary", err)
					testutil.FailErr(t, "wait for the analysis", p.Wait(t.Context()))
				}
				if got := p.Epoch(); got != want {
					t.Fatalf("%s: %d analyses, want %d", step, got, want)
				}
			}
			readers("unread", 1)
			p.Changed(t.Context(), dir)
			testutil.FailErr(t, "wait for the analysis", p.Wait(t.Context()))
			readers("unread after a change", 2)
			registry = nil
			readers("read again", 3)
		})
	}
}

// A canceled caller learned nothing about the index.
func TestCanceledReaderStartsNoAnalysis(t *testing.T) {
	p := newProviderWithAnalyze(func(context.Context, string) (*Brief, error) { return &Brief{}, nil })
	t.Cleanup(func() { _ = p.Close() })
	p.catalog = generationIndex(2)
	p.resolveCatalogRoot = func(context.Context, string) (CatalogRoot, bool, error) {
		return CatalogRoot{ProjectID: "p", RootID: "r"}, true, nil
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.Brief(gone, t.TempDir())
	testutil.FailErr(t, "read summary for a canceled caller", err)
	if got := p.Epoch(); got != 0 {
		t.Fatalf("a canceled caller started %d analyses", got)
	}
}

type generationIndex uint64

func (generationIndex) OpenIndex(context.Context, string, sourcecatalog.Root, time.Duration) (*sourcecatalog.IndexReader, sourcecatalog.TreeStatus, error) {
	return nil, sourcecatalog.TreeStatus{}, errors.New("not opened here")
}

func (g generationIndex) IndexStatus(context.Context, string, sourcecatalog.Root) (sourcecatalog.TreeStatus, error) {
	return sourcecatalog.TreeStatus{Revision: uint64(g), Complete: true}, nil
}

func (generationIndex) RootFileCount(context.Context, string, sourcecatalog.Root, sourcecatalog.FileScope, time.Duration) (sourcecatalog.RootFiles, error) {
	return sourcecatalog.RootFiles{}, nil
}

// An unread registry says nothing about which project a folder belongs to.
func TestUnreadRegistryIsNotAnUnregisteredFolder(t *testing.T) {
	p := newProviderWithAnalyze(nil)
	t.Cleanup(func() { _ = p.Close() })
	failure := errors.New("project registry unread")
	p.catalog = generationIndex(1)
	p.resolveCatalogRoot = func(context.Context, string) (CatalogRoot, bool, error) { return CatalogRoot{}, false, failure }
	if empty, err := p.KnownEmpty(t.Context(), t.TempDir()); empty || !errors.Is(err, failure) {
		t.Fatalf("KnownEmpty = %v, %v, want the registry failure", empty, err)
	}
	if _, err := p.analyze(t.Context(), t.TempDir()); !errors.Is(err, failure) {
		t.Fatalf("analysis = %v, want the registry failure", err)
	}
}
