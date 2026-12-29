package native

import (
	"strings"
	"testing"
)

func TestUnsavedEditorPublicationNoteClarifiesNativeVsExternalReaders(t *testing.T) {
	note := (landing{editor: true, saved: false}).publicationNote()
	if !strings.Contains(note, "still holds its earlier content") {
		t.Fatalf("note %q missing stale disk notice", note)
	}
	if !strings.Contains(note, "external") || !strings.Contains(note, "unsaved editor text") {
		t.Fatalf("note %q does not distinguish external disk readers from native unsaved-text readers", note)
	}
}
