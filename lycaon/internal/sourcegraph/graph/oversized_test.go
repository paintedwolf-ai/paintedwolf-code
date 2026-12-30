package graph

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

func TestOverlayOversizedReadAndHeader(t *testing.T) {
	bigText := "package demo;\n" + strings.Repeat("x", MaxFileBytes)
	smallText := "package demo;\nclass Small {}\n"
	base := fixture(map[string]string{"Big.java": bigText, "Small.java": smallText})
	files, err := base.Files(t.Context(), ReadsPath)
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

	// Build a real overlay edit through overlay.apply on an analyzed small file.
	hv := &headerFixture{view: base, header: map[string][]byte{"Big.java": []byte(bigText[:MaxHeaderBytes])}}
	ov := overlay{View: hv, files: slices.Clone(files), content: map[string]string{}}
	edited := "package edited;\nclass Small {}\n"
	u := &unit{file: smallFile, text: smallText}
	a := &analysis{docs: []*document{{unit: u}}}
	smallOnly := overlay{View: hv, files: []File{smallFile}, content: map[string]string{}}
	if !smallOnly.apply(a, []relation.Hunk{{Path: "Small.java", Start: 0, End: len("package demo;"), Original: "package demo;", Replacement: "package edited;"}}) {
		t.Fatal("overlay.apply rejected valid edit")
	}
	editedFiles, err := smallOnly.Files(t.Context(), ReadsPath)
	if err != nil || len(editedFiles) != 1 {
		t.Fatalf("edited files: %v %v", editedFiles, err)
	}
	updatedSmall := editedFiles[0]
	if updatedSmall.Digest == smallFile.Digest || updatedSmall.Size != int64(len(edited)) {
		t.Fatalf("apply did not update file identity: old=%+v new=%+v", smallFile, updatedSmall)
	}

	// Updated identity succeeds for both Read and Header.
	if b, err := smallOnly.Read(t.Context(), updatedSmall); err != nil || string(b) != edited {
		t.Fatalf("overlay.Read on updated file: %q err=%v", b, err)
	}
	if h, err := smallOnly.Header(t.Context(), updatedSmall); err != nil || string(h) != edited {
		t.Fatalf("overlay.Header on updated file: %q err=%v", h, err)
	}

	// Stale original File for the same path must not yield the new bytes on Read or Header.
	if b, err := smallOnly.Read(t.Context(), smallFile); !errors.Is(err, ErrRevoked) || b != nil {
		t.Fatalf("overlay.Read served stale file: %q err=%v", b, err)
	}
	if h, err := smallOnly.Header(t.Context(), smallFile); !errors.Is(err, ErrRevoked) || h != nil {
		t.Fatalf("overlay.Header served stale file: %q err=%v", h, err)
	}

	// Caller-forged oversized size on a non-oversized path must be rejected as ErrRevoked, not ErrOversized.
	forgedSize := updatedSmall
	forgedSize.Size = MaxFileBytes + 1
	if b, err := smallOnly.Read(t.Context(), forgedSize); !errors.Is(err, ErrRevoked) || b != nil {
		t.Fatalf("overlay.Read trusted caller-supplied size: %q err=%v", b, err)
	}

	// Cancellation and underlying authority revocation are honored for edited content.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if b, err := smallOnly.Read(canceled, updatedSmall); !errors.Is(err, context.Canceled) || b != nil {
		t.Fatalf("overlay.Read ignored cancellation: %q err=%v", b, err)
	}
	if h, err := smallOnly.Header(canceled, updatedSmall); !errors.Is(err, context.Canceled) || h != nil {
		t.Fatalf("overlay.Header ignored cancellation: %q err=%v", h, err)
	}
	hv.revoked = true
	if b, err := smallOnly.Read(t.Context(), updatedSmall); !errors.Is(err, ErrRevoked) || b != nil {
		t.Fatalf("overlay.Read ignored underlying revocation: %q err=%v", b, err)
	}
	if h, err := smallOnly.Header(t.Context(), updatedSmall); !errors.Is(err, ErrRevoked) || h != nil {
		t.Fatalf("overlay.Header ignored underlying revocation: %q err=%v", h, err)
	}
	hv.revoked = false

	// Unedited oversized file: Read refuses with ErrOversized, Header delegates to HeaderView.
	if b, err := ov.Read(t.Context(), bigFile); !errors.Is(err, ErrOversized) || b != nil {
		t.Fatalf("overlay.Read on oversized: len=%d err=%v", len(b), err)
	}
	if h, err := ov.Header(t.Context(), bigFile); err != nil || !bytes.Equal(h, []byte(bigText[:MaxHeaderBytes])) {
		t.Fatalf("overlay.Header on oversized: len=%d err=%v", len(h), err)
	}
	// Stale digest for oversized file is rejected on Header.
	staleBig := bigFile
	staleBig.Digest = strings.Repeat("0", 64)
	if h, err := ov.Header(t.Context(), staleBig); !errors.Is(err, ErrRevoked) || h != nil {
		t.Fatalf("overlay.Header served stale oversized digest: len=%d err=%v", len(h), err)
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
