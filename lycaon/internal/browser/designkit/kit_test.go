package designkit

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFontCatalogComplete(t *testing.T) {
	for _, family := range GetCatalog().Fonts {
		f, ok := LookupFont(family)
		if !ok {
			t.Fatalf("catalog font %q cannot be resolved", family)
		}
		data, err := FontFile(f.File)
		if err != nil {
			t.Fatalf("font %s: %v", f.Family, err)
		}
		if len(data) < 1000 {
			t.Fatalf("font %s too small: %d", f.Family, len(data))
		}
	}
}

func TestDocumentHTMLIncludesKit(t *testing.T) {
	html, err := DocumentHTML(Options{
		Theme:    "dark",
		BodyHTML: `<h1 class="kit-font-display">Hello</h1><svg class="kit-icon"><use href="#kit-check"/></svg>`,
	})
	testutil.FailErr(t, "DocumentHTML failed", err)
	for _, want := range []string{
		`data-kit-theme="dark"`,
		`font-family:"Inter"`,
		`data:font/woff2;base64,`,
		`id="kit-check"`,
		`--kit-bg`,
		`kit-font-display`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("document missing %q", want)
		}
	}
	// Unreferenced icons stay out of the sprite.
	if strings.Contains(html, `id="kit-airplane"`) || strings.Count(html, `id="kit-`) > 5 {
		t.Fatalf("expected reference-scoped sprite, got oversized sprite")
	}
}

func TestIconCatalogExpanded(t *testing.T) {
	if count := len(GetCatalog().Icons); count < 400 {
		t.Fatalf("expected expanded icon catalog, got %d", count)
	}
	for _, name := range []string{"house", "triangle-alert", "search", "settings", "x", "trash-2", "mail"} {
		if _, ok := LookupIcon(name); !ok {
			t.Fatalf("missing icon %q", name)
		}
	}
	if _, ok := LookupIcon("close"); ok {
		t.Fatal("unexpected non-catalog icon")
	}
}

func TestUnknownIconRefsSuggests(t *testing.T) {
	unknown := UnknownIconRefs(`<use href="#kit-search"/><use href="#kit-sear"/>`)
	if unknown == nil || len(unknown.Unknown) != 1 {
		t.Fatalf("got %#v", unknown)
	}
	if !slices.Contains(unknown.Suggestions, "search") {
		t.Fatalf("got %#v", unknown)
	}
}

func TestIconGroupsNonEmpty(t *testing.T) {
	groups := IconGroups()
	if len(groups) < 8 {
		t.Fatalf("groups: %d", len(groups))
	}
	for _, g := range groups {
		if g.ID == "" || len(g.Icons) == 0 {
			t.Fatalf("empty group %#v", g)
		}
	}
}

func TestGetCatalogListsAssets(t *testing.T) {
	c := GetCatalog()
	if len(c.Fonts) != len(fonts) || len(c.Icons) != len(icons) {
		t.Fatalf("catalog assets: %d fonts, %d icons", len(c.Fonts), len(c.Icons))
	}
	for _, name := range c.Icons {
		if _, ok := LookupIcon(name); !ok {
			t.Fatalf("catalog icon %q cannot be resolved", name)
		}
	}
	if len(c.IconGroups) == 0 || c.IconNaming == "" || len(c.Icons) == 0 {
		t.Fatalf("catalog incomplete: groups=%d naming=%t icons=%d", len(c.IconGroups), c.IconNaming != "", len(c.Icons))
	}
	if len(c.Viewports) == 0 || len(c.Themes) != 3 {
		t.Fatalf("catalog incomplete: %#v", c)
	}
}

func TestFontFaceCSSInlinesWOFF2(t *testing.T) {
	css := FontFaceCSS()
	if !strings.Contains(css, `font-family:"Fraunces"`) {
		t.Fatal("missing Fraunces face")
	}
	if !strings.Contains(css, "data:font/woff2;base64,") {
		t.Fatal("expected inlined font data URL")
	}
	if strings.Contains(css, KitOrigin+"fonts/") {
		t.Fatal("font faces must not depend on kit origin fetch")
	}
}

func TestValidateFontsRejectsUnknown(t *testing.T) {
	if err := ValidateFonts([]string{"Inter", "Comic Sans"}); err == nil {
		t.Fatal("expected unknown font error")
	}
	if err := ValidateFonts([]string{"Inter", "Fraunces"}); err != nil {
		testutil.FailErr(t, "ValidateFonts failed", err)
	}
}

func TestLookupViewportPreset(t *testing.T) {
	p, ok := LookupViewportPreset("phone")
	if !ok || p.Width != 390 {
		t.Fatalf("phone preset: %#v", p)
	}
	if _, ok := LookupViewportPreset("watch"); ok {
		t.Fatal("expected missing preset")
	}
}

func TestIconsReferencedInMarkup(t *testing.T) {
	got := IconsReferencedInMarkup(`<use href="#kit-home"></use><use xlink:href="#kit-arrow-right"/>`)
	if len(got) != 2 || got[0] != "arrow-right" || got[1] != "home" {
		t.Fatalf("got %#v", got)
	}
}

func TestIconsReferencedInMarkupOnlyReadsUseHref(t *testing.T) {
	markup := `<p>See #kit-plain-text in prose</p>` +
		`<!-- #kit-in-comment <use href="#kit-commented-use"/> -->` +
		`<a href="#kit-anchor-link">jump</a>` +
		`<svg><use href="#kit-check"/><use xlink:href="#kit-nonexistent-icon"/></svg>`

	got := IconsReferencedInMarkup(markup)
	if len(got) != 2 || got[0] != "check" || got[1] != "nonexistent-icon" {
		t.Fatalf("IconsReferencedInMarkup got %#v, want [check nonexistent-icon]", got)
	}

	validMarkup := `<p>Doc mentions #kit-not-an-icon</p><!-- #kit-comment --><a href="#kit-section">go</a><svg><use href="#kit-check"/></svg>`
	if unknown := UnknownIconRefs(validMarkup); unknown != nil {
		t.Fatalf("expected nil unknown icons for valid markup, got %#v", unknown)
	}

	unknown := UnknownIconRefs(markup)
	if unknown == nil || len(unknown.Unknown) != 1 || unknown.Unknown[0] != "nonexistent-icon" {
		t.Fatalf("UnknownIconRefs got %#v, want [nonexistent-icon]", unknown)
	}
}

func TestProvenanceEmbedded(t *testing.T) {
	data, err := readEmbedded("provenance.yaml")
	testutil.FailErr(t, "readEmbedded failed", err)
	text := string(data)
	for _, want := range []string{"OFL-1.1", "ISC", "Inter", "Lucide"} {
		if !strings.Contains(text, want) {
			t.Fatalf("provenance missing %q", want)
		}
	}
}
