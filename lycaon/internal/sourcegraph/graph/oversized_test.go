package graph

import (
	"context"
	"strings"
	"testing"
)

type headerFixture struct {
	view    View
	header  map[string][]byte
	revoked bool
}

func (h *headerFixture) Identity() Identity { return h.view.Identity() }
func (h *headerFixture) Files(ctx context.Context, reads Reads) ([]File, error) {
	if h.revoked {
		return nil, ErrRevoked
	}
	return h.view.Files(ctx, reads)
}
func (h *headerFixture) Validate(ctx context.Context) error {
	if h.revoked {
		return ErrRevoked
	}
	return h.view.Validate(ctx)
}
func (h *headerFixture) PythonPackageMarker(ctx context.Context, dir string) (PackageMarker, error) {
	if h.revoked {
		return PackageMarkerUnknown, ErrRevoked
	}
	return h.view.PythonPackageMarker(ctx, dir)
}
func (h *headerFixture) Read(ctx context.Context, f File) ([]byte, error) {
	if h.revoked {
		return nil, ErrRevoked
	}
	if f.Size > MaxFileBytes {
		return nil, ErrOversized
	}
	return h.view.Read(ctx, f)
}
func (h *headerFixture) Header(ctx context.Context, f File) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.revoked {
		return nil, ErrRevoked
	}
	if b, ok := h.header[f.Path]; ok {
		return append([]byte(nil), b...), nil
	}
	data, err := h.view.Read(ctx, f)
	if err != nil {
		return nil, err
	}
	return data[:min(len(data), MaxHeaderBytes)], nil
}

func TestLoadLimitedMarksOversizedFile(t *testing.T) {
	bigText := strings.Repeat(" ", MaxFileBytes+1)
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	src := NewSourceWithBudget(cache, fixture(map[string]string{"big.py": bigText, "ok.py": "def f(): pass\n"}), &countedParser{}, nil)
	defer src.Close()
	snap, err := src.LoadLimited(t.Context(), []string{"calls", "diagnostics"})
	if err != nil {
		t.Fatalf("LoadLimited: %v", err)
	}
	reasons := map[string]string{}
	for _, row := range snap.Tables["diagnostics"] {
		if path, ok := row[4].(string); ok {
			reasons[path] = row[0].(string)
		}
	}
	if reasons["big.py"] != "oversized" || reasons["ok.py"] != "resource_limit" {
		t.Fatalf("unexpected LoadLimited reasons: %v", reasons)
	}
}
