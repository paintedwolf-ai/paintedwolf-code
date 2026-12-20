package graph

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type headerFixture struct {
	view   View
	header map[string][]byte
}

func (h headerFixture) Identity() Identity                        { return h.view.Identity() }
func (h headerFixture) Files(ctx context.Context) ([]File, error) { return h.view.Files(ctx) }
func (h headerFixture) Validate(ctx context.Context) error        { return h.view.Validate(ctx) }
func (h headerFixture) Read(ctx context.Context, f File) ([]byte, error) {
	if f.Size > MaxFileBytes {
		return nil, ErrOversized
	}
	return h.view.Read(ctx, f)
}
func (h headerFixture) Header(ctx context.Context, f File) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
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

func TestOverlayOversizedReadAndHeader(t *testing.T) {
	bigText := "package demo;\n" + strings.Repeat("x", MaxFileBytes)
	smallText := "package demo;\nclass Small {}\n"
	base := fixture(map[string]string{"Big.java": bigText, "Small.java": smallText})
	files, err := base.Files(t.Context())
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	var bigFile, smallFile File
	for _, f := range files {
		if f.Path == "Big.java" {
			bigFile = f
		} else {
			smallFile = f
		}
	}

	// Overlay wrapping a HeaderView delegates Header and refuses Read on oversized.
	hv := headerFixture{view: base, header: map[string][]byte{"Big.java": []byte(bigText[:MaxHeaderBytes])}}
	ov := overlay{View: hv, files: files, content: map[string]string{"Small.java": "package edited;\n"}}
	if b, err := ov.Read(t.Context(), bigFile); !errors.Is(err, ErrOversized) || b != nil {
		t.Fatalf("overlay.Read on oversized: len=%d err=%v", len(b), err)
	}
	if h, err := ov.Header(t.Context(), bigFile); err != nil || !bytes.Equal(h, []byte(bigText[:MaxHeaderBytes])) {
		t.Fatalf("overlay.Header on oversized: len=%d err=%v", len(h), err)
	}
	if h, err := ov.Header(t.Context(), smallFile); err != nil || string(h) != "package edited;\n" {
		t.Fatalf("overlay.Header on edited small file: %q err=%v", h, err)
	}

	// Overlay wrapping a plain View without HeaderView refuses oversized Header and reads small Header.
	plain := overlay{View: base, files: files}
	if h, err := plain.Header(t.Context(), bigFile); !errors.Is(err, ErrOversized) || h != nil {
		t.Fatalf("plain overlay.Header on oversized: len=%d err=%v", len(h), err)
	}
	if h, err := plain.Header(t.Context(), smallFile); err != nil || string(h) != smallText {
		t.Fatalf("plain overlay.Header on small: %q err=%v", h, err)
	}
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
