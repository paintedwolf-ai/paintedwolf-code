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

// An unread registry says nothing about which project a folder belongs to.
func TestUnreadRegistryIsNotAnUnregisteredFolder(t *testing.T) {
	p := newProviderWithAnalyze(nil)
	t.Cleanup(func() { _ = p.Close() })
	failure := errors.New("project registry unread")
	p.catalog = unreadIndex{}
	p.resolveCatalogRoot = func(context.Context, string) (CatalogRoot, bool, error) { return CatalogRoot{}, false, failure }
	if empty, err := p.KnownEmpty(t.Context(), t.TempDir()); empty || !errors.Is(err, failure) {
		t.Fatalf("KnownEmpty = %v, %v, want the registry failure", empty, err)
	}
	if _, err := p.analyze(t.Context(), t.TempDir()); !errors.Is(err, failure) {
		t.Fatalf("analysis = %v, want the registry failure", err)
	}
}
