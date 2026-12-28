package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/theme"
)

func TestAuthorSchemaOpacityMatchesCompilerPlanes(t *testing.T) {
	t.Parallel()

	raw, err := authorSchema()
	testutil.FailErr(t, "generate author schema", err)

	var doc struct {
		Properties struct {
			Tokens struct {
				Properties map[string]struct {
					Pattern string `json:"pattern"`
				} `json:"properties"`
			} `json:"tokens"`
		} `json:"properties"`
	}
	testutil.FailErr(t, "unmarshal author schema", json.Unmarshal(raw, &doc))

	wantOpaque := []string{
		"background",
		"surface-chrome",
		"surface-offset",
		"surface-raised",
	}
	var gotOpaque []string
	for id, prop := range doc.Properties.Tokens.Properties {
		if prop.Pattern == opaqueColorPattern {
			gotOpaque = append(gotOpaque, id)
		}
	}
	slices.Sort(gotOpaque)
	if !slices.Equal(gotOpaque, wantOpaque) {
		t.Fatalf("opaque schema tokens = %v, want %v", gotOpaque, wantOpaque)
	}

	baseTokens := func() map[string]string {
		return map[string]string{
			"background":  "#ffffff",
			"surface":     "#f5f5f7",
			"border":      "#d2d2d7",
			"text":        "#1d1d1f",
			"text-muted":  "#55555a",
			"text-subtle": "#6e6e73",
			"accent":      "#005fcc",
			"accent-text": "#005fcc",
			"danger":      "#b3261e",
		}
	}

	for _, plane := range wantOpaque {
		t.Run("opaque_"+plane, func(t *testing.T) {
			t.Parallel()
			pat := doc.Properties.Tokens.Properties[plane].Pattern
			re, err := regexp.Compile(pat)
			testutil.FailErr(t, "compile pattern for "+plane, err)

			for _, valid := range []string{"#ffffff", "#ffffffFf", "#fffffffF", "#ffffffFF", "#ffffffff"} {
				if !re.MatchString(valid) {
					t.Fatalf("schema pattern %q rejected valid opaque %s=%q", pat, plane, valid)
				}
				tokens := baseTokens()
				tokens[plane] = valid
				if _, err := theme.Compile(theme.Declaration{
					Name:       "Opacity Check",
					Appearance: theme.AppearanceLight,
					Tokens:     tokens,
				}); err != nil {
					t.Fatalf("Compile rejected valid opaque %s=%q: %v", plane, valid, err)
				}
			}

			for _, translucent := range []string{"#ffffff80", "#ffffff00", "#fffffffe"} {
				if re.MatchString(translucent) {
					t.Fatalf("schema pattern %q admitted translucent %s=%q", pat, plane, translucent)
				}
				tokens := baseTokens()
				tokens[plane] = translucent
				_, err := theme.Compile(theme.Declaration{
					Name:       "Opacity Check",
					Appearance: theme.AppearanceLight,
					Tokens:     tokens,
				})
				var faults *theme.FaultsError
				if !errors.As(err, &faults) {
					t.Fatalf("Compile(%s=%q) err = %v, want *theme.FaultsError", plane, translucent, err)
				}
				wantField := "tokens." + plane
				found := false
				for _, f := range faults.Faults {
					if f.Field == wantField {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("Compile(%s=%q) faults = %v, want field %s", plane, translucent, faults.Faults, wantField)
				}
			}
		})
	}

	t.Run("non_opaque_selection_supports_alpha", func(t *testing.T) {
		t.Parallel()
		pat := doc.Properties.Tokens.Properties["selection"].Pattern
		if pat != colorPattern {
			t.Fatalf("selection pattern = %q, want %q", pat, colorPattern)
		}
		re, err := regexp.Compile(pat)
		testutil.FailErr(t, "compile selection pattern", err)
		if !re.MatchString("#005fcc33") {
			t.Fatalf("selection pattern %q rejected translucent hex", pat)
		}
		tokens := baseTokens()
		tokens["selection"] = "#005fcc33"
		if _, err := theme.Compile(theme.Declaration{
			Name:       "Alpha Selection",
			Appearance: theme.AppearanceLight,
			Tokens:     tokens,
		}); err != nil {
			t.Fatalf("Compile rejected translucent selection: %v", err)
		}
	})
}
