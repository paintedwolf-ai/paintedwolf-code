package native

import "testing"

func TestEditorReviewRefRoundTripAndValidation(t *testing.T) {
	ref := EditorReviewRef{DocumentID: "doc-1", OperationID: "op-2"}
	if !ref.Valid() {
		t.Fatalf("expected valid ref, got invalid: %+v", ref)
	}
	encoded := ref.String()
	parsed, isEditor := ParseEditorReviewRef(encoded)
	if !isEditor || !parsed.Valid() || parsed != ref {
		t.Fatalf("ParseEditorReviewRef(%q) = (%+v, %v), want (%+v, true)", encoded, parsed, isEditor, ref)
	}

	for _, raw := range []string{
		"editor/only-op",
		"editor//op",
		"editor/doc/",
		"editor/doc/op/extra",
		"editor/",
	} {
		parsed, isEditor := ParseEditorReviewRef(raw)
		if !isEditor || parsed.Valid() {
			t.Fatalf("ParseEditorReviewRef(%q) = (%+v, %v), want (invalid, true)", raw, parsed, isEditor)
		}
	}

	if parsed, isEditor := ParseEditorReviewRef("disk-op-1"); isEditor || parsed.Valid() {
		t.Fatalf("ParseEditorReviewRef(disk-op-1) = (%+v, %v), want (zero, false)", parsed, isEditor)
	}
}
