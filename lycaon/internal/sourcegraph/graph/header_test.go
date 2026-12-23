package graph

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type countingReadView struct {
	View
	reads int
}

func (v *countingReadView) Read(ctx context.Context, f File) ([]byte, error) {
	v.reads++
	return v.View.Read(ctx, f)
}

type denyBudget struct{}

func (denyBudget) Reserve(context.Context, string, int64) (func(), error) {
	return nil, ErrLimit
}

func TestHeaderPackageNeverCallsReadWithoutHeaderView(t *testing.T) {
	base := fixture(map[string]string{"Big.java": "package demo;\n" + strings.Repeat(" ", MaxFileBytes)})
	files, err := base.Files(t.Context(), ReadsPath)
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	v := &countingReadView{View: base}
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	src := NewSourceWithBudget(cache, v, &countedParser{}, nil)
	defer src.Close()
	f := files[0]
	f.Lang = "java"
	pkg, known, err := src.headerPackage(t.Context(), f)
	if err != nil || known || pkg != "" {
		t.Fatalf("without HeaderView: pkg=%q known=%v err=%v", pkg, known, err)
	}
	if v.reads != 0 {
		t.Fatalf("headerPackage called Read %d times", v.reads)
	}
}

func TestHeaderPackageChargeFailureReturnsUnknown(t *testing.T) {
	text := "package demo;\n" + strings.Repeat(" ", MaxFileBytes)
	base := fixture(map[string]string{"Big.java": text})
	files, err := base.Files(t.Context(), ReadsPath)
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	hv := &headerFixture{view: base, header: map[string][]byte{"Big.java": []byte(text[:MaxHeaderBytes])}}
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	src := NewSourceWithBudget(cache, hv, &countedParser{}, denyBudget{})
	defer src.Close()
	f := files[0]
	f.Lang = "java"
	pkg, known, err := src.headerPackage(t.Context(), f)
	if err != nil || known || pkg != "" {
		t.Fatalf("with failed charge: pkg=%q known=%v err=%v", pkg, known, err)
	}
}

func TestHeaderPackageCanceledContextPropagates(t *testing.T) {
	text := "package demo;\n" + strings.Repeat(" ", MaxFileBytes)
	base := fixture(map[string]string{"Big.java": text})
	files, err := base.Files(t.Context(), ReadsPath)
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	hv := &headerFixture{view: base, header: map[string][]byte{"Big.java": []byte(text[:MaxHeaderBytes])}}
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	src := NewSourceWithBudget(cache, hv, &countedParser{}, nil)
	defer src.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := files[0]
	f.Lang = "java"
	_, _, err = src.headerPackage(ctx, f)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context: got %v, want context.Canceled", err)
	}
}
