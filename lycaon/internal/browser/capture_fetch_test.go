package browser

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStaticEntryAndFetchDecodeURLOnce(t *testing.T) {
	root := t.TempDir()
	absRoot, err := PrepareStaticRoot(root)
	testutil.FailErr(t, "prepare static root", err)

	files := map[string]string{
		"my page.html":            "<html><body>space page</body></html>",
		"my%20page.html":          "<html><body>literal percent page</body></html>",
		"my style.css":            "body { color: green; }",
		"my%20style.css":          "body { color: blue; }",
		"café.html":               "<html><body>cafe page</body></html>",
		"日本語/résumé.css":          "body { content: 'ok'; }",
	}
	for rel, content := range files {
		full := filepath.Join(absRoot, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(content), 0o600))
	}

	fetcher := &CaptureFetch{Root: absRoot, Origin: StaticOrigin}

	cases := []struct {
		name     string
		entry    string
		rawURL   string
		wantBody string
	}{
		{
			name:     "space filename decoded once",
			entry:    "my page.html",
			wantBody: files["my page.html"],
		},
		{
			name:     "literal percent filename decoded once",
			entry:    "my%20page.html",
			wantBody: files["my%20page.html"],
		},
		{
			name:     "linked stylesheet with space",
			rawURL:   StaticOrigin + "my%20style.css",
			wantBody: files["my style.css"],
		},
		{
			name:     "linked stylesheet with literal percent",
			rawURL:   StaticOrigin + "my%2520style.css",
			wantBody: files["my%20style.css"],
		},
		{
			name:     "non-ASCII html entry",
			entry:    "café.html",
			wantBody: files["café.html"],
		},
		{
			name:     "non-ASCII nested linked file",
			entry:    "日本語/résumé.css",
			wantBody: files["日本語/résumé.css"],
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			navURL := tc.rawURL
			if tc.entry != "" {
				var err error
				navURL, err = JoinStaticEntry(tc.entry)
				testutil.FailErr(t, "JoinStaticEntry", err)
				testutil.FailErr(t, "requireStaticEntry", requireStaticEntry(absRoot, tc.entry, navURL, nil))
			}
			ans := fetcher.decide(http.MethodGet, navURL)
			if ans.status != http.StatusOK {
				t.Fatalf("decide(%q): status=%d fail=%q pass=%v", navURL, ans.status, ans.fail, ans.pass)
			}
			if string(ans.body) != tc.wantBody {
				t.Fatalf("decide(%q): got %q want %q", navURL, string(ans.body), tc.wantBody)
			}
		})
	}

	// Direct filesystem paths keep literal percent sequences untouched.
	directLiteral := filepath.Join(absRoot, "my%20page.html")
	if got := normalizeStaticEntry(root, absRoot, directLiteral); got != "my%20page.html" {
		t.Fatalf("normalizeStaticEntry(%q) = %q, want %q", directLiteral, got, "my%20page.html")
	}
	directSpace := filepath.Join(absRoot, "my page.html")
	if got := normalizeStaticEntry(root, absRoot, directSpace); got != "my page.html" {
		t.Fatalf("normalizeStaticEntry(%q) = %q, want %q", directSpace, got, "my page.html")
	}
}
