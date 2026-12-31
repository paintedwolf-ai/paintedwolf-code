package bundleverify

import "testing"

func TestMatchSourceFilePathIgnoresRstDocumentationPaths(t *testing.T) {
	for _, docPath := range []string{
		"/Users/someone/docs/README.rst",
		"/Users/someone/docs/guide.rst.bak",
		"/Users/someone/docs/section.rst/index",
	} {
		if leak, ok := matchSourceFilePath(docPath); ok {
			t.Fatalf("matchSourceFilePath(%q) = (%q, true), want false for documentation path", docPath, leak)
		}
	}

	for _, tc := range []struct {
		candidate string
		want      string
	}{
		{"/Users/someone/src/document-core/src/lib.rs", "/Users/someone/src/document-core/src/lib.rs"},
		{"/Users/someone/src/document-core/src/lib.rsattempt", "/Users/someone/src/document-core/src/lib.rs"},
		{"/Users/someone/src/document-core/src/lib.rstry_from", "/Users/someone/src/document-core/src/lib.rs"},
		{"/Users/someone/src/pkg/main.go", "/Users/someone/src/pkg/main.go"},
	} {
		got, ok := matchSourceFilePath(tc.candidate)
		if !ok || got != tc.want {
			t.Fatalf("matchSourceFilePath(%q) = (%q, %v), want (%q, true)", tc.candidate, got, ok, tc.want)
		}
	}
}
