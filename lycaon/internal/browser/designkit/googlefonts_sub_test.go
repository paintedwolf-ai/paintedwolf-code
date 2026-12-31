package designkit

import (
	"bytes"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseGoogleFontFamiliesCSS2(t *testing.T) {
	u, err := url.Parse("https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600;700&family=JetBrains+Mono:wght@400;500&display=swap")
	testutil.FailErr(t, "parse css2 font URL", err)
	got := ParseGoogleFontFamilies(u)
	if len(got) != 2 || got[0] != "Inter" || got[1] != "JetBrains Mono" {
		t.Fatalf("got %#v", got)
	}
}

func TestParseGoogleFontFamiliesCSS1Pipe(t *testing.T) {
	u, err := url.Parse("https://fonts.googleapis.com/css?family=Inter:400,700|Roboto:300")
	testutil.FailErr(t, "parse css1 font URL", err)
	got := ParseGoogleFontFamilies(u)
	if len(got) != 2 || got[0] != "Inter" || got[1] != "Roboto" {
		t.Fatalf("got %#v", got)
	}
}

var fontFaceURLPattern = regexp.MustCompile(`url\("([^"]+)"\)`)

func TestGoogleFontsSubstituteCSSKnownAndUnknown(t *testing.T) {
	cssURL, err := url.Parse("https://fonts.googleapis.com/css2?family=Inter:wght@400;700&family=Comic+Sans&family=JetBrains+Mono:wght@400&display=swap")
	testutil.FailErr(t, "parse google fonts css2 url", err)
	cssResp, handled := FontSubstitute(cssURL)
	if !handled || cssResp.Status != http.StatusOK {
		t.Fatalf("FontSubstitute(css2) = handled=%v status=%d", handled, cssResp.Status)
	}
	css := string(cssResp.Body)
	if !strings.Contains(css, `font-family:"Inter"`) {
		t.Fatalf("missing Inter: %s", css)
	}
	if !strings.Contains(css, `font-family:"JetBrains Mono"`) {
		t.Fatalf("missing JetBrains: %s", css)
	}
	if !strings.Contains(css, `skipped unknown family "Comic Sans"`) {
		t.Fatalf("expected skip comment: %s", css)
	}
	if strings.Count(css, "@font-face") != 2 {
		t.Fatalf("want 2 @font-face, got %s", css)
	}

	// Load each face from its own URL emitted in the CSS and verify exact bytes.
	matches := fontFaceURLPattern.FindAllStringSubmatch(css, -1)
	wantFiles := []string{"Inter.woff2", "JetBrainsMono.woff2"}
	if len(matches) != len(wantFiles) {
		t.Fatalf("emitted %d font URLs, want %d: %s", len(matches), len(wantFiles), css)
	}
	for i, match := range matches {
		rawURL := match[1]
		wantURL := KitOrigin + "fonts/" + wantFiles[i]
		if rawURL != wantURL {
			t.Fatalf("face %d URL = %q, want %q", i, rawURL, wantURL)
		}
		faceURL, parseErr := url.Parse(rawURL)
		testutil.FailErr(t, "parse face URL "+rawURL, parseErr)
		faceResp, ok := FontSubstitute(faceURL)
		if !ok || faceResp.Status != http.StatusOK || faceResp.Headers["Content-Type"] != "font/woff2" {
			t.Fatalf("FontSubstitute(%q) = ok=%v status=%d headers=%v", rawURL, ok, faceResp.Status, faceResp.Headers)
		}
		wantBytes, readErr := readEmbedded("fonts/" + wantFiles[i])
		testutil.FailErr(t, "read embedded "+wantFiles[i], readErr)
		if !bytes.Equal(faceResp.Body, wantBytes) {
			t.Fatalf("face %q bytes differed from embedded fonts/%s (%d vs %d bytes)", rawURL, wantFiles[i], len(faceResp.Body), len(wantBytes))
		}
	}

	// Also verify direct fonts.gstatic.com substitution serves exact font bytes and blocks unknown slugs.
	gstaticURL, err := url.Parse("https://fonts.gstatic.com/s/jetbrainsmono/v24/x.woff2")
	testutil.FailErr(t, "parse gstatic url", err)
	gstaticResp, ok := FontSubstitute(gstaticURL)
	if !ok || gstaticResp.Blocked || gstaticResp.Status != http.StatusOK {
		t.Fatalf("FontSubstitute(gstatic jetbrainsmono) = ok=%v blocked=%v status=%d", ok, gstaticResp.Blocked, gstaticResp.Status)
	}
	jbBytes, err := readEmbedded("fonts/JetBrainsMono.woff2")
	testutil.FailErr(t, "read JetBrainsMono.woff2", err)
	if !bytes.Equal(gstaticResp.Body, jbBytes) {
		t.Fatalf("gstatic jetbrainsmono bytes differed (%d vs %d)", len(gstaticResp.Body), len(jbBytes))
	}
	unknownGstatic, err := url.Parse("https://fonts.gstatic.com/s/comicsans/v1/x.woff2")
	testutil.FailErr(t, "parse unknown gstatic url", err)
	if resp, ok := FontSubstitute(unknownGstatic); !ok || !resp.Blocked {
		t.Fatalf("unknown gstatic font = ok=%v blocked=%v, want handled+blocked", ok, resp.Blocked)
	}
}

func TestShippedFontsMatchCatalogInventory(t *testing.T) {
	entries, err := embedded.ReadDir("fonts")
	testutil.FailErr(t, "read embedded fonts dir", err)
	var shipped []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		shipped = append(shipped, entry.Name())
	}
	var catalogFiles []string
	for _, family := range GetCatalog().Fonts {
		f, ok := LookupFont(family)
		if !ok {
			t.Fatalf("catalog font %q could not be resolved", family)
		}
		catalogFiles = append(catalogFiles, f.File)
	}
	slices.Sort(shipped)
	slices.Sort(catalogFiles)
	if !slices.Equal(shipped, catalogFiles) {
		t.Fatalf("shipped font files %v != catalog font files %v", shipped, catalogFiles)
	}
	for _, name := range shipped {
		u, err := url.Parse(KitOrigin + "fonts/" + name)
		testutil.FailErr(t, "parse kit font url", err)
		resp, ok := FontSubstitute(u)
		if !ok || resp.Status != http.StatusOK {
			t.Fatalf("FontSubstitute(%q) = ok=%v status=%d", u, ok, resp.Status)
		}
		want, err := readEmbedded("fonts/" + name)
		testutil.FailErr(t, "read shipped font "+name, err)
		if !bytes.Equal(resp.Body, want) {
			t.Fatalf("served bytes for %s differed from shipped file", name)
		}
	}
}

func TestLookupFontByCompactName(t *testing.T) {
	f, ok := LookupFontByCompactName("jetbrainsmono")
	if !ok || f.Family != "JetBrains Mono" {
		t.Fatalf("got %#v ok=%v", f, ok)
	}
	if _, ok := LookupFontByCompactName("comic-sans"); ok {
		t.Fatal("expected miss")
	}
}

func TestGstaticFamilySlug(t *testing.T) {
	if g := gstaticFamilySlug("/s/inter/v20/UcCO3.woff2"); g != "inter" {
		t.Fatalf("got %q", g)
	}
	if g := gstaticFamilySlug("/s/jetbrainsmono/v24/x.ttf"); g != "jetbrainsmono" {
		t.Fatalf("got %q", g)
	}
}
