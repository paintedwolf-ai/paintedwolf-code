package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type multiLangLease struct {
	*lease
}

func (l *multiLangLease) Files(context.Context, Reads) ([]File, error) {
	var files []File
	for path, src := range l.data {
		lang := "python"
		if strings.HasSuffix(path, ".go") {
			lang = "go"
		}
		files = append(files, File{
			Path:   path,
			Lang:   lang,
			Size:   int64(len(src)),
			Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(src))),
		})
	}
	return files, nil
}

func (l *multiLangLease) FilesUnder(ctx context.Context, reads Reads, prefix string) ([]File, error) {
	all, err := l.Files(ctx, reads)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, f := range all {
		if relation.MatchesPrefix(f.Path, prefix) {
			out = append(out, f)
		}
	}
	return out, nil
}

type preparingParser struct {
	countedParser
	mu             sync.Mutex
	preparedLangs  []string
	prepareInPrep  []bool
	parseInPrep    []bool
	inPrep         func() bool
	onPrepareEntry func(ctx context.Context, lang string) error
}

func (p *preparingParser) PrepareParsers(ctx context.Context, files []File) error {
	seen := map[string]struct{}{}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := seen[f.Lang]; ok {
			continue
		}
		seen[f.Lang] = struct{}{}
		p.mu.Lock()
		p.preparedLangs = append(p.preparedLangs, f.Lang)
		if p.inPrep != nil {
			p.prepareInPrep = append(p.prepareInPrep, p.inPrep())
		}
		p.mu.Unlock()
		if p.onPrepareEntry != nil {
			if err := p.onPrepareEntry(ctx, f.Lang); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (p *preparingParser) Parse(ctx context.Context, f File, src []byte) (Syntax, error) {
	p.mu.Lock()
	if p.inPrep != nil {
		p.parseInPrep = append(p.parseInPrep, p.inPrep())
	}
	p.mu.Unlock()
	return p.countedParser.Parse(ctx, f, src)
}

func (p *preparingParser) resetPrepared() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	got := slices.Clone(p.preparedLangs)
	p.preparedLangs = nil
	p.prepareInPrep = nil
	p.parseInPrep = nil
	return got
}

func TestSourceLoadPreparesOnlyUncachedParsersInsidePreparation(t *testing.T) {
	c := NewCacheWithBudget(nil)
	var mu sync.Mutex
	paused := false
	prepCalls := 0
	isPaused := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return paused
	}
	ctx := relation.WithPreparation(t.Context(), func(c context.Context, fn func(context.Context) error) error {
		mu.Lock()
		paused = true
		prepCalls++
		mu.Unlock()
		defer func() {
			mu.Lock()
			paused = false
			mu.Unlock()
		}()
		return fn(c)
	})

	p := &preparingParser{inPrep: isPaused}
	l := &multiLangLease{fixture(map[string]string{
		"py/a.py": "def alpha(): pass\n",
		"go/b.go": "package b\nfunc Beta() {}\n",
	})}
	s := NewSourceWithBudget(c, l, p, c.memory.external)
	defer func() { _ = s.Close(); _ = c.Close() }()

	// 1. Query on files loads NO parsers (only listing runs in preparation).
	if _, err := s.Load(ctx, []string{"files"}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	if got := p.resetPrepared(); len(got) != 0 {
		t.Fatalf("files query prepared parsers %v, want none", got)
	}
	if prepCalls == 0 {
		t.Fatal("files query did not run listing inside preparation")
	}

	// 2. Query with a folder prefix prepares ONLY that prefix's parser, inside
	// preparation, while Parse runs OUTSIDE preparation.
	if _, err := s.LoadPrefix(ctx, []string{"nodes"}, "py/"); err != nil {
		t.Fatalf("load prefix py/: %v", err)
	}
	if got := p.preparedLangs; !slices.Equal(got, []string{"python"}) {
		t.Fatalf("prefix py/ prepared %v, want [python]", got)
	}
	if len(p.prepareInPrep) != 1 || !p.prepareInPrep[0] {
		t.Fatalf("PrepareParsers ran outside preparation: %v", p.prepareInPrep)
	}
	if len(p.parseInPrep) == 0 || slices.Contains(p.parseInPrep, true) {
		t.Fatalf("Parse ran inside preparation: %v", p.parseInPrep)
	}
	p.resetPrepared()

	// 3. Repeat query answered from s.live loads NO parsers.
	if _, err := s.LoadPrefix(ctx, []string{"nodes"}, "py/"); err != nil {
		t.Fatalf("repeat prefix py/: %v", err)
	}
	if got := p.resetPrepared(); len(got) != 0 {
		t.Fatalf("live-cached query prepared %v, want none", got)
	}

	// 4. New Source sharing cache: py/a.py is already cached, so full load
	// prepares ONLY go (not python).
	s2 := NewSourceWithBudget(c, l, p, c.memory.external)
	defer func() { _ = s2.Close() }()
	if _, err := s2.Load(ctx, []string{"nodes"}); err != nil {
		t.Fatalf("second source full load: %v", err)
	}
	if got := p.resetPrepared(); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("cache-warm full load prepared %v, want only [go]", got)
	}

	// 5. Caller cancel during PrepareParsers stops immediately.
	cancelCtx, cancel := context.WithCancel(ctx)
	c3 := NewCacheWithBudget(nil)
	p3 := &preparingParser{
		onPrepareEntry: func(context.Context, string) error {
			cancel()
			return nil
		},
	}
	s3 := NewSourceWithBudget(c3, l, p3, c3.memory.external)
	defer func() { _ = s3.Close(); _ = c3.Close() }()
	if _, err := s3.Load(cancelCtx, []string{"nodes"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PrepareParsers err = %v, want context.Canceled", err)
	}
	if got := p3.resetPrepared(); len(got) != 1 {
		t.Fatalf("canceled PrepareParsers prepared %d languages (%v), want 1 (stopped between parsers)", len(got), got)
	}
}

func TestSourceLoadPreparesParsersForNewRelationUnderSamePrefix(t *testing.T) {
	c := NewCacheWithBudget(nil)
	p := &preparingParser{}
	l := &multiLangLease{fixture(map[string]string{
		"py/a.py": "def alpha(): pass\n",
		"go/b.go": "package b\nfunc Beta() {}\n",
	})}
	s := NewSourceWithBudget(c, l, p, c.memory.external)
	defer func() { _ = s.Close(); c.Revoke(l.id.RootID) }()

	// Populate s.compact so s.trimmable() is false.
	if _, err := s.Load(t.Context(), []string{"definitions"}); err != nil {
		t.Fatalf("load definitions: %v", err)
	}
	// Populate s.live for prefix py/ with relation nodes.
	if _, err := s.LoadPrefix(t.Context(), []string{"nodes"}, "py/"); err != nil {
		t.Fatalf("load prefix nodes: %v", err)
	}
	p.resetPrepared()
	// Evict cached syntax so a cold parse would need parser preparation.
	c.mu.Lock()
	clear(c.byKey)
	c.mu.Unlock()

	// Request a new relation (calls) under the same prefix py/ while s.trimmable() is false.
	if _, err := s.LoadPrefix(t.Context(), []string{"calls"}, "py/"); err != nil {
		t.Fatalf("load prefix calls: %v", err)
	}
	if got := p.resetPrepared(); !slices.Equal(got, []string{"python"}) {
		t.Fatalf("new relation under same prefix prepared %v, want [python]", got)
	}
}
